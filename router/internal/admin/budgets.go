package admin

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Budgets: optional ceilings on what an API key, or a user or team across all
// their keys, may use per calendar day and month. They are checked when a
// request arrives; one already accepted runs to its end, so what is in flight
// when a ceiling is reached goes over it.
//
// Days and months are UTC, as the hourly usage buckets are.

// Budget is a set of ceilings. nil means no limit; 0 allows nothing.
type Budget struct {
	DayTokens, MonthTokens *int64
	// Cost ceilings are in micro-units of the display currency, and count
	// charged and estimated cost together: a ceiling has to err on the side of
	// stopping.
	DayCost, MonthCost *int64
}

// Empty reports whether the budget limits nothing.
func (b Budget) Empty() bool {
	return b.DayTokens == nil && b.MonthTokens == nil && b.DayCost == nil && b.MonthCost == nil
}

func (b Budget) validate() error {
	for _, l := range []*int64{b.DayTokens, b.MonthTokens, b.DayCost, b.MonthCost} {
		if l != nil && *l < 0 {
			return fmt.Errorf("a budget must not be negative")
		}
	}
	return nil
}

func (b Budget) String() string {
	var parts []string
	for i, v := range []string{formatTokens(b.DayTokens), formatTokens(b.MonthTokens), formatAmount(b.DayCost), formatAmount(b.MonthCost)} {
		if v != "" {
			parts = append(parts, []string{"tokens/day", "tokens/month", "cost/day", "cost/month"}[i]+"="+v)
		}
	}
	if parts == nil {
		return "no limit"
	}
	return strings.Join(parts, " ")
}

// formatTokens and formatAmount write a limit as its form field holds it: blank
// for none. parseTokens and parseAmount read it back.
func formatTokens(n *int64) string {
	if n == nil {
		return ""
	}
	return strconv.FormatInt(*n, 10)
}

func formatAmount(micro *int64) string {
	if micro == nil {
		return ""
	}
	if *micro%microPerUnit == 0 {
		return strconv.FormatInt(*micro/microPerUnit, 10)
	}
	return strings.TrimRight(fmt.Sprintf("%d.%06d", *micro/microPerUnit, *micro%microPerUnit), "0")
}

// maxBudget bounds a limit in tokens or in whole currency units, so that a
// slip of the keyboard is caught and the micro-units fit in 64 bits.
const maxBudget = 1_000_000_000_000

func parseTokens(s string) (*int64, error) {
	s = strings.NewReplacer(",", "", "_", "", " ", "").Replace(s)
	if s == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > maxBudget {
		return nil, fmt.Errorf("%q is not a whole number of tokens from 0 to 1 trillion", s)
	}
	return &n, nil
}

func parseAmount(s string) (*int64, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if s == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f >= 0 && f <= maxBudget) {
		return nil, fmt.Errorf("%q is not an amount from 0 to 1 trillion", s)
	}
	micro := int64(math.Round(f * microPerUnit))
	return &micro, nil
}

// Spend is what a key or an owner has used so far today and this month.
type Spend struct{ DayTokens, MonthTokens, DayCost, MonthCost int64 }

// A budget is stored, and usage counted, under one of these subjects. Usage is
// counted by a key's label, as it is recorded, so revoking a key and creating it
// again under the same name does not start its day afresh.
func ownerSubject(owner string) string         { return "owner:" + owner }
func keyUsageSubject(owner, lbl string) string { return "key:" + owner + "/" + lbl }
func keyBudgetSubject(keyHash string) string   { return "key:" + keyHash }

const (
	dayFormat   = "2006-01-02"
	monthFormat = "2006-01"
)

// --- Counting ---

// tokenCount is one model's share of a period.
type tokenCount struct{ prompt, cached, completion int64 }

// ledger counts the tokens used in recent days and months, so that a request can
// be checked without a query. It is filled from the usage table at startup and
// then kept up as usage is recorded, before that usage is written out.
//
// Each period is kept under its own name rather than reset when the date
// changes, so a clock set back over midnight finds the day it left.
type ledger struct {
	mu      sync.Mutex
	periods map[string]map[string]map[string]tokenCount // period → subject → model
}

// ledgerSlack is how far back finished periods are kept.
const ledgerSlack = 48 * time.Hour

func (l *ledger) add(period, subject, model string, c tokenCount) {
	subjects := l.periods[period]
	if subjects == nil {
		subjects = make(map[string]map[string]tokenCount)
		l.periods[period] = subjects
	}
	models := subjects[subject]
	if models == nil {
		models = make(map[string]tokenCount)
		subjects[subject] = models
	}
	t := models[model]
	t.prompt += c.prompt
	t.cached += c.cached
	t.completion += c.completion
	models[model] = t
}

func (l *ledger) record(at time.Time, owner, keyLabel, model string, c tokenCount) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, period := range []string{at.UTC().Format(dayFormat), at.UTC().Format(monthFormat)} {
		l.add(period, ownerSubject(owner), model, c)
		l.add(period, "key:"+keyLabel, model, c) // keyLabel is "owner/label"
	}
}

// used sums a period under the rates in force now, as every other cost figure is.
func (l *ledger) used(period, subject string, pricing map[string]ModelPricing) (tokens, cost int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var whole, part int64
	for model, c := range l.periods[period][subject] {
		tokens += c.prompt + c.completion
		p, ok := pricing[model]
		if !ok {
			continue
		}
		cached := p.InputPPM
		if p.CachedPPM != nil {
			cached = *p.CachedPPM
		}
		// Whole and fractional micro-units apart, for the reason costSum gives.
		at := func(f func(int64) int64) int64 {
			return (c.prompt-c.cached)*f(p.InputPPM) + c.cached*f(cached) + c.completion*f(p.OutputPPM)
		}
		whole += at(func(ppm int64) int64 { return ppm / 1_000_000 })
		part += at(func(ppm int64) int64 { return ppm % 1_000_000 })
	}
	return tokens, whole + part/1_000_000
}

// prune drops periods that ended more than ledgerSlack before now.
func (l *ledger) prune(now time.Time) {
	from := now.UTC().Add(-ledgerSlack)
	l.mu.Lock()
	defer l.mu.Unlock()
	for period := range l.periods {
		if period < from.Format(dayFormat[:len(period)]) {
			delete(l.periods, period)
		}
	}
}

// loadLedger counts the usage already stored.
func (s *State) loadLedger() error {
	from := s.now().UTC().Add(-ledgerSlack)
	rows, err := s.db.Query(`SELECT substr(bucket, 1, 10), owner, key_label, model,
			SUM(prompt_tokens), SUM(cached_prompt_tokens), SUM(completion_tokens)
		FROM usage_hourly u WHERE bucket >= ?
			AND bucket >= COALESCE((SELECT h.bucket FROM history_start h WHERE h.owner = u.owner), bucket)
		GROUP BY 1, 2, 3, 4`, from.Format(monthFormat))
	if err != nil {
		return err
	}
	defer rows.Close()
	l := &ledger{periods: make(map[string]map[string]map[string]tokenCount)}
	for rows.Next() {
		var day, owner, label, model string
		var c tokenCount
		if err := rows.Scan(&day, &owner, &label, &model, &c.prompt, &c.cached, &c.completion); err != nil {
			return err
		}
		at, err := time.Parse(dayFormat, day)
		if err != nil {
			continue
		}
		l.record(at, owner, label, model, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	l.prune(s.now())
	s.ledger = l
	return nil
}

// spend is what a subject has used in the current day and month.
func (s *State) spend(subject string, pricing map[string]ModelPricing) Spend {
	now := s.now().UTC()
	var out Spend
	out.DayTokens, out.DayCost = s.ledger.used(now.Format(dayFormat), subject, pricing)
	out.MonthTokens, out.MonthCost = s.ledger.used(now.Format(monthFormat), subject, pricing)
	return out
}

// --- Admission ---

// WithinBudget narrows the models a request may use to those the key's budget
// and its owner's still allow. A token budget that is used up allows none; a
// cost budget that is used up still allows models that cost nothing.
//
// When it leaves any out, reason says which budget was reached, without naming
// the owner or any figure, and resets is when that changes (zero for a budget of
// 0, which no new day changes).
func (s *State) WithinBudget(key string, models []string) (allowed []string, reason string, resets time.Time, err error) {
	cred := s.credentialFor(key)
	if cred == nil {
		return nil, "", time.Time{}, errors.New("unknown API key")
	}
	budgets, err := s.cachedBudgets()
	if err != nil {
		return nil, "", time.Time{}, err
	}
	keyBudget := budgets[keyBudgetSubject(cred.key.KeyHash)]
	ownerBudget := budgets[ownerSubject(cred.key.Owner)]
	if keyBudget.Empty() && ownerBudget.Empty() {
		return models, "", time.Time{}, nil
	}
	pricing, err := s.cachedPricing()
	if err != nil {
		return nil, "", time.Time{}, err
	}

	var free []string // the ones a cost budget has nothing to say about
	for _, m := range models {
		if !pricing[m].Priced() {
			free = append(free, m)
		}
	}
	tokens, cost := s.reached(keyBudget, keyUsageSubject(cred.key.Owner, cred.key.Label), "this API key", pricing)
	t, c := s.reached(ownerBudget, ownerSubject(cred.key.Owner), "the account this API key belongs to", pricing)
	tokens, cost = tokens.later(t), cost.later(c)
	switch {
	case tokens.reason != "" && len(free) == 0:
		stop := tokens.later(cost)
		return nil, stop.reason, stop.resets, nil
	case tokens.reason != "":
		return nil, tokens.reason, tokens.resets, nil
	case cost.reason != "":
		return free, cost.reason, cost.resets, nil
	}
	return models, "", time.Time{}, nil
}

// reachedLimit is a budget limit that has been used up; the zero value is none.
type reachedLimit struct {
	reason string
	resets time.Time // zero = not by itself
}

// later returns whichever limit holds longer: the one to report, since the
// request will not be accepted before then.
func (a reachedLimit) later(b reachedLimit) reachedLimit {
	switch {
	case a.reason == "":
		return b
	case b.reason == "" || a.resets.IsZero():
		return a
	case b.resets.IsZero() || b.resets.After(a.resets):
		return b
	}
	return a
}

// reached returns the token and cost limits of b that subject has used up.
func (s *State) reached(b Budget, subject, whose string, pricing map[string]ModelPricing) (tokens, cost reachedLimit) {
	if b.Empty() {
		return
	}
	now := s.now().UTC()
	tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	nextMonth := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	used := s.spend(subject, pricing)
	check := func(limit *int64, used int64, kind, period string, until time.Time) reachedLimit {
		switch {
		case limit == nil || used < *limit:
			return reachedLimit{}
		case *limit == 0:
			return reachedLimit{reason: fmt.Sprintf("the %s budget of %s is 0", kind, whose)}
		}
		return reachedLimit{resets: until, reason: fmt.Sprintf("the %s budget of %s for %s is used up; it resets at %s UTC",
			kind, whose, period, until.Format("2006-01-02 15:04"))}
	}
	tokens = check(b.DayTokens, used.DayTokens, "token", "today", tomorrow).
		later(check(b.MonthTokens, used.MonthTokens, "token", "this month", nextMonth))
	cost = check(b.DayCost, used.DayCost, "cost", "today", tomorrow).
		later(check(b.MonthCost, used.MonthCost, "cost", "this month", nextMonth))
	return tokens, cost
}

// --- Storage ---

func (s *State) cachedBudgets() (map[string]Budget, error) {
	c := s.cached()
	if b := c.budgets.Load(); b != nil {
		return *b, nil
	}
	rows, err := s.db.Query(`SELECT subject, day_tokens, month_tokens, day_cost_micro, month_cost_micro FROM budgets`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]Budget)
	for rows.Next() {
		var subject string
		var b Budget
		if err := rows.Scan(&subject, &b.DayTokens, &b.MonthTokens, &b.DayCost, &b.MonthCost); err != nil {
			return nil, err
		}
		out[subject] = b
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.budgets.Store(&out)
	return out, nil
}

func (s *State) cachedPricing() (map[string]ModelPricing, error) {
	c := s.cached()
	if p := c.pricing.Load(); p != nil {
		return *p, nil
	}
	pricing, err := s.ModelPricingAll()
	if err != nil {
		return nil, err
	}
	c.pricing.Store(&pricing)
	return pricing, nil
}

// SetKeyBudget replaces an API key's budget. An empty one removes it.
func (s *State) SetKeyBudget(keyHash string, b Budget) error {
	if _, ok := s.LookupAPIKeyByHash(keyHash); !ok {
		return fmt.Errorf("key not found")
	}
	return s.setBudget(keyBudgetSubject(keyHash), b)
}

// SetOwnerBudget replaces the budget of a user, or of a team given as
// "team:<id>", across all the keys they own.
func (s *State) SetOwnerBudget(owner string, b Budget) error {
	if id, ok := strings.CutPrefix(owner, "team:"); ok {
		if _, ok := s.LookupTeam(id); !ok {
			return fmt.Errorf("team not found: %s", id)
		}
	} else if _, ok := s.LookupUser(owner); !ok {
		return fmt.Errorf("user not found: %s", owner)
	}
	return s.setBudget(ownerSubject(owner), b)
}

func (s *State) setBudget(subject string, b Budget) error {
	if err := b.validate(); err != nil {
		return err
	}
	if b.Empty() {
		_, err := s.db.Exec(`DELETE FROM budgets WHERE subject = ?`, subject)
		return err
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO budgets (subject, day_tokens, month_tokens, day_cost_micro, month_cost_micro)
		VALUES (?, ?, ?, ?, ?)`, subject, b.DayTokens, b.MonthTokens, b.DayCost, b.MonthCost)
	return err
}

// budgetSchema stores budgets by subject; NULL is no limit. The triggers remove
// one with whatever it belongs to, however that comes to be deleted, so that a
// new account does not inherit the limits of an old one of the same name.
const budgetSchema = `
	CREATE TABLE IF NOT EXISTS budgets (
		subject          TEXT PRIMARY KEY,
		day_tokens       INTEGER,
		month_tokens     INTEGER,
		day_cost_micro   INTEGER,
		month_cost_micro INTEGER
	);
	CREATE TRIGGER IF NOT EXISTS budgets_key_gone AFTER DELETE ON api_keys BEGIN
		DELETE FROM budgets WHERE subject = 'key:' || OLD.key_hash;
	END;
	CREATE TRIGGER IF NOT EXISTS budgets_user_gone AFTER DELETE ON users BEGIN
		DELETE FROM budgets WHERE subject = 'owner:' || OLD.username;
	END;
	CREATE TRIGGER IF NOT EXISTS budgets_team_gone AFTER DELETE ON teams BEGIN
		DELETE FROM budgets WHERE subject = 'owner:team:' || OLD.id;
	END;`
