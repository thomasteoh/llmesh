package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"llmesh/pkg/types"
)

// The watcher notices the events that nothing in particular causes, by
// comparing what is true now with what it last announced. What it announced is
// stored, so a client that is lost while the router restarts is still reported
// and nothing is reported twice.

const (
	watchEvery = 5 * time.Second
	// goneAfter is how long a client or model must be missing. A client that
	// restarts, or withdraws a model for half a minute, is not news.
	goneAfter = time.Minute
	// Failures and budgets are looked at less often.
	watchSlowEvery = time.Minute
	failingWindow  = 10 * time.Minute
	failingLeast   = 5

	watchStateKey = "webhooks.announced"
)

// announced is what the watcher last said. Its maps are by name.
type announced struct {
	Clients map[string]bool   `json:"clients"` // whether online
	Models  map[string]bool   `json:"models"`  // whether served
	Failing map[string]bool   `json:"failing"`
	Budgets map[string]string `json:"budgets"` // when each used-up one resets
}

type webhookWatcher struct {
	hooks *Webhooks
	state *State
	// fleet lists the connected clients and the models of each.
	fleet func() map[string][]string

	said    announced
	missing map[string]time.Time // "client …" or "model …" → since when
}

func newWebhookWatcher(hooks *Webhooks, fleet func() map[string][]string) *webhookWatcher {
	w := &webhookWatcher{hooks: hooks, state: hooks.state, fleet: fleet, missing: map[string]time.Time{}}
	if v := w.state.setting(watchStateKey); v != "" {
		if err := json.Unmarshal([]byte(v), &w.said); err != nil {
			hooks.log.Warn("webhooks: what was announced is unreadable; starting afresh", "error", err)
			w.said = announced{}
		}
	}
	w.said.fill()
	return w
}

func (a *announced) fill() {
	if a.Clients == nil {
		a.Clients = map[string]bool{}
	}
	if a.Models == nil {
		a.Models = map[string]bool{}
	}
	// Earlier releases kept the names of what had gone.
	for _, m := range []map[string]bool{a.Clients, a.Models} {
		maps.DeleteFunc(m, func(_ string, there bool) bool { return !there })
	}
	if a.Failing == nil {
		a.Failing = map[string]bool{}
	}
	if a.Budgets == nil {
		a.Budgets = map[string]string{}
	}
}

func (w *webhookWatcher) run(ctx context.Context) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	var slow time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		w.save(w.checkFleet)
		if now := w.hooks.now(); now.Sub(slow) >= watchSlowEvery {
			slow = now
			w.save(w.checkFailing)
			w.save(w.checkBudgets)
		}
	}
}

// save runs a check and stores what it announced, if anything.
func (w *webhookWatcher) save(check func() bool) {
	if !check() {
		return
	}
	b, err := json.Marshal(w.said)
	if err == nil {
		_, err = w.state.db.execStat(`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, watchStateKey, string(b))
	}
	if err != nil {
		w.hooks.log.Error("webhooks: what was announced could not be stored", "error", err)
	}
}

func (w *webhookWatcher) checkFleet() bool {
	clients := w.fleet()
	models := map[string]bool{}
	for _, served := range clients {
		for _, m := range served {
			models[m] = true
		}
	}
	a := w.compare("client ", w.said.Clients, slices.Sorted(maps.Keys(clients)),
		func(name string) {
			served := slices.Sorted(slices.Values(clients[name]))
			w.hooks.Emit(EventClientOnline, fmt.Sprintf("Client %s is online, serving %s.", name, orNothing(served)), map[string]any{"client": name, "models": served})
		},
		func(name string) {
			w.hooks.Emit(EventClientOffline, fmt.Sprintf("Client %s is offline.", name), map[string]any{"client": name})
		})
	b := w.compare("model ", w.said.Models, slices.Sorted(maps.Keys(models)),
		func(name string) {
			w.hooks.Emit(EventModelAvailable, fmt.Sprintf("Model %s is available.", name), map[string]any{"model": name})
		},
		func(name string) {
			w.hooks.Emit(EventModelUnavailable, fmt.Sprintf("Model %s is unavailable: no client is serving it.", name), map[string]any{"model": name})
		})
	return a || b
}

func orNothing(names []string) string {
	if len(names) == 0 {
		return "no models"
	}
	return strings.Join(names, ", ")
}

// compare announces names that appeared, at once, and those that have been gone
// for goneAfter.
func (w *webhookWatcher) compare(kind string, said map[string]bool, present []string, came, went func(string)) (changed bool) {
	for _, name := range present {
		delete(w.missing, kind+name)
		if !said[name] {
			said[name], changed = true, true
			came(name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(said)) {
		if slices.Contains(present, name) {
			continue
		}
		since, ok := w.missing[kind+name]
		if !ok {
			w.missing[kind+name] = w.hooks.now()
		} else if w.hooks.now().Sub(since) >= goneAfter {
			delete(w.missing, kind+name)
			changed = true
			delete(said, name)
			went(name)
		}
	}
	return changed
}

// checkFailing reads the request log. An attempt the backend refused as the
// caller's mistake says nothing about the model.
func (w *webhookWatcher) checkFailing() (changed bool) {
	rows, err := w.state.db.Query(`SELECT model, COUNT(*), SUM(outcome <> ?) FROM request_log
		WHERE at >= ? AND outcome <> ? AND NOT (outcome = ? AND status BETWEEN 400 AND 499) GROUP BY model ORDER BY model`,
		types.OutcomeOK, w.hooks.now().Add(-failingWindow).UnixMilli(), types.OutcomeStopped, types.OutcomeError)
	if err != nil {
		w.hooks.log.Error("webhooks: read request log", "error", err)
		return false
	}
	defer rows.Close()
	type count struct {
		model       string
		all, failed int
	}
	var counts []count
	for rows.Next() {
		var c count
		if err := rows.Scan(&c.model, &c.all, &c.failed); err != nil {
			w.hooks.log.Error("webhooks: read request log", "error", err)
			return false
		}
		counts = append(counts, c)
	}
	if err := rows.Err(); err != nil {
		w.hooks.log.Error("webhooks: read request log", "error", err)
		return false
	}
	for _, c := range counts {
		data := map[string]any{"model": c.model, "attempts": c.all, "failed": c.failed, "window_minutes": int(failingWindow.Minutes())}
		tally := fmt.Sprintf("%d of %d attempts failed in the last %d minutes.", c.failed, c.all, int(failingWindow.Minutes()))
		switch {
		case !w.said.Failing[c.model] && c.all >= failingLeast && c.failed*2 >= c.all:
			w.said.Failing[c.model], changed = true, true
			w.hooks.Emit(EventModelFailing, "Model "+c.model+" is failing: "+tally, data)
		case w.said.Failing[c.model] && c.failed*4 < c.all:
			delete(w.said.Failing, c.model)
			changed = true
			w.hooks.Emit(EventModelRecovered, "Model "+c.model+" has recovered: "+tally, data)
		}
	}
	return changed
}

// checkBudgets announces a budget once for each period it runs out in, and again
// if it was raised meanwhile and ran out anew.
func (w *webhookWatcher) checkBudgets() bool {
	budgets, err := w.state.cachedBudgets()
	if err != nil {
		w.hooks.log.Error("webhooks: read budgets", "error", err)
		return false
	}
	pricing, err := w.state.cachedPricing()
	if err != nil {
		w.hooks.log.Error("webhooks: read pricing", "error", err)
		return false
	}
	now := map[string]string{}
	for _, subject := range slices.Sorted(maps.Keys(budgets)) {
		kind, name, usage := "user", "", subject
		if owner, ok := strings.CutPrefix(subject, "owner:"); ok {
			name = owner
			if team, ok := strings.CutPrefix(owner, "team:"); ok {
				kind, name = "team", team
			}
		} else {
			k, ok := w.state.LookupAPIKeyByHash(strings.TrimPrefix(subject, "key:"))
			if !ok {
				continue
			}
			kind, name, usage = "key", k.Owner+"/"+k.Label, keyUsageSubject(k.Owner, k.Label)
		}
		tokens, cost := w.state.reached(budgets[subject], usage, kind+" "+name, pricing)
		for what, r := range map[string]reachedLimit{"token": tokens, "cost": cost} {
			if r.reason == "" || r.resets.IsZero() {
				continue // a budget of 0 was never there to run out
			}
			id, resets := subject+" "+what, r.resets.UTC().Format(time.RFC3339)
			now[id] = resets
			if w.said.Budgets[id] != resets {
				w.hooks.Emit(EventBudgetReached, strings.ToUpper(r.reason[:1])+r.reason[1:]+".", map[string]any{"kind": kind, "name": name, "resets_at": resets})
			}
		}
	}
	changed := !maps.Equal(now, w.said.Budgets)
	w.said.Budgets = now
	return changed
}
