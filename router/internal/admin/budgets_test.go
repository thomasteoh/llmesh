package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/api"
	"llmesh/router/internal/correlation"
	"llmesh/router/internal/dedup"
)

func ptr(n int64) *int64 { return &n }

// budgetRouter is the API handler on a real state store, with a worker that
// answers when told to.
type budgetRouter struct {
	t     *testing.T
	s     *State
	rec   *UsageRecorder
	h     *api.Handler
	store *correlation.Store

	mu     sync.Mutex
	queued []types.InferenceRequest
	// respond answers a queued request; nil answers it at once in 100 tokens.
	respond func(types.InferenceRequest)
}

func (b *budgetRouter) Clients() []types.ClientSummary {
	return []types.ClientSummary{{ID: "c1", Name: "gpu", Owner: "bob", Token: "tok", MaxConcurrent: 9,
		Models: map[string]bool{"local": true, "paid": true}}}
}
func (b *budgetRouter) JobRefsOn(string) []types.JobRef        { return nil }
func (b *budgetRouter) Wake()                                  {}
func (b *budgetRouter) Len() int                               { return 0 }
func (b *budgetRouter) PopByID(string) *types.InferenceRequest { return nil }
func (b *budgetRouter) Push(types.InferenceRequest)            {}
func (b *budgetRouter) TryPush(req types.InferenceRequest) bool {
	b.mu.Lock()
	b.queued = append(b.queued, req)
	respond := b.respond
	b.mu.Unlock()
	if respond == nil {
		respond = func(req types.InferenceRequest) { b.answer(req, 100) }
	}
	go respond(req)
	return true
}

func (b *budgetRouter) answer(req types.InferenceRequest, tokens int) {
	b.store.Send(types.ChunkMsg{Type: "chunk", RequestID: req.ID, Model: b.model(req), Delta: "ok", Done: true,
		FinishReason: "stop", Usage: &types.UsageInfo{PromptTokens: tokens / 2, CompletionTokens: tokens - tokens/2}})
}

// model is what the scheduler would pick: the first model the request may use.
func (b *budgetRouter) model(req types.InferenceRequest) string {
	if len(req.AllowedModels) > 0 {
		return req.AllowedModels[0]
	}
	return req.Model
}

func (b *budgetRouter) last() types.InferenceRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.queued[len(b.queued)-1]
}

func newBudgetRouter(t *testing.T) *budgetRouter {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := storeState(t) // user bob, key "sk" labelled bob/k
	b := &budgetRouter{t: t, s: s, rec: NewUsageRecorder(s, log), store: correlation.New(log)}
	b.rec.Close() // its loop prunes at startup, which would drop the caches at some moment of a test
	must(t, s.AddAlias("chat", "paid"))
	must(t, s.AddAlias("chat", "local"))
	must(t, s.SetModelPricing("paid", 10_000_000, 10_000_000, BasisActual)) // 0.001 per 100 tokens
	b.h = &api.Handler{Keys: s, Fleet: b, Aliases: s, Opts: s, Usage: b.rec, Queue: b, Correlation: b.store,
		Scheduler: b, Access: s, Budgets: s, Dedup: dedup.New(log)}
	return b
}

func (b *budgetRouter) at(day string) {
	b.t.Helper()
	now, err := time.Parse("2006-01-02 15:04", day)
	must(b.t, err)
	b.s.now = func() time.Time { return now }
}

func (b *budgetRouter) request(ctx context.Context, key, model string, stream bool) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"one two three four five six"}]}`, model, stream)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	b.h.OpenAI()(w, r)
	return w
}

func (b *budgetRouter) send(key, model string) *httptest.ResponseRecorder {
	return b.request(b.t.Context(), key, model, false)
}

func (b *budgetRouter) want(key, model string, code int) *httptest.ResponseRecorder {
	b.t.Helper()
	w := b.send(key, model)
	if w.Code != code {
		b.t.Fatalf("%s asking for %s: got %d %s, want %d", key, model, w.Code, w.Body, code)
	}
	return w
}

func TestBudget_NoneByDefault(t *testing.T) {
	b := newBudgetRouter(t)
	for range 3 {
		b.want("sk", "paid", 200)
	}
}

func TestBudget_RefusalSaysWhichAndWhen(t *testing.T) {
	b := newBudgetRouter(t)
	b.s.now = time.Now
	must(t, b.s.SetKeyBudget(HashSecret("sk"), Budget{DayTokens: ptr(150)}))
	b.want("sk", "local", 200) // 100 used
	b.want("sk", "local", 200) // 200 used: a request accepted below the limit may go over it
	w := b.want("sk", "local", 429)
	var body struct {
		Error struct{ Message, Type, Code string }
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &body))
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02") + " 00:00 UTC"
	if body.Error.Code != "insufficient_quota" || !strings.Contains(body.Error.Message, "token budget of this API key for today") ||
		!strings.Contains(body.Error.Message, tomorrow) {
		t.Errorf("refusal %+v", body.Error)
	}
	if n, _ := strconv.Atoi(w.Header().Get("Retry-After")); n < 1 || n > 86400 {
		t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
	}

	// The owner's limit is reported without naming them or their usage.
	must(t, b.s.SetKeyBudget(HashSecret("sk"), Budget{}))
	must(t, b.s.SetOwnerBudget("bob", Budget{MonthTokens: ptr(150)}))
	msg := b.want("sk", "local", 429).Body.String()
	if !strings.Contains(msg, "account this API key belongs to for this month") || strings.Contains(msg, "bob") ||
		strings.Contains(msg, "150") || strings.Contains(msg, "200") {
		t.Errorf("refusal %s", msg)
	}
}

// An owner's budget covers all their keys, whatever those keys are scoped to,
// and a new key does not escape it. A team is its own owner.
func TestBudget_OwnerAcrossKeys(t *testing.T) {
	b := newBudgetRouter(t)
	team, err := b.s.CreateTeam("ops", "Ops", "", "")
	must(t, err)
	must(t, b.s.AddTeamMember(team.ID, "bob", false))
	// A team acts with its own roles.
	key := func(secret, owner string, scope KeyScope) {
		must(t, b.s.AddAPIKey(APIKey{Label: secret, Owner: owner, KeyHash: HashSecret(secret), Scope: scope, CreatedAt: time.Now()}))
	}
	key("t1", "team:ops", KeyScope{})
	key("t2", "team:ops", KeyScope{Models: []string{"local"}})
	must(t, b.s.SetOwnerBudget("bob", Budget{DayTokens: ptr(100)}))
	must(t, b.s.SetOwnerBudget("team:ops", Budget{DayTokens: ptr(200)}))

	b.want("sk", "local", 200)
	key("scoped", "bob", KeyScope{Models: []string{"local"}, Endpoints: []string{"/v1/chat/completions"}})
	b.want("scoped", "local", 429)
	b.want("sk", "local", 429)
	b.want("t1", "local", 200)
	b.want("t2", "local", 200)
	b.want("t1", "local", 429)
	b.want("t2", "local", 429)
}

// Revoking a key and creating it again under its name keeps its day's usage,
// though not its budget.
func TestBudget_RecreatedKeyKeepsItsUsage(t *testing.T) {
	b := newBudgetRouter(t)
	b.want("sk", "local", 200)
	must(t, b.s.RevokeAPIKey("bob", HashSecret("sk"), false))
	must(t, b.s.AddAPIKey(APIKey{Label: "k", Owner: "bob", KeyHash: HashSecret("sk2"), CreatedAt: time.Now()}))
	b.want("sk2", "local", 200)
	must(t, b.s.SetKeyBudget(HashSecret("sk2"), Budget{DayTokens: ptr(200)}))
	b.want("sk2", "local", 429)
	var n int
	must(t, b.s.db.QueryRow(`SELECT COUNT(*) FROM budgets`).Scan(&n))
	if n != 1 {
		t.Errorf("%d budgets stored, want 1", n)
	}
}

// A cost budget stops only what costs something: an alias falls to its free
// target, and naming the paid one, or one client's copy of it, is refused.
func TestBudget_CostLeavesFreeModels(t *testing.T) {
	b := newBudgetRouter(t)
	must(t, b.s.SetKeyBudget(HashSecret("sk"), Budget{DayCost: ptr(1000)})) // 0.001
	b.want("sk", "local", 200)
	b.want("sk", "local", 200)
	b.want("sk", "paid", 200)
	if w := b.want("sk", "paid", 429); !strings.Contains(w.Body.String(), "cost budget") {
		t.Errorf("refusal %s", w.Body)
	}
	b.want("sk", "paid@gpu", 429)
	b.want("sk", "local@gpu", 200)
	b.want("sk", "chat", 200)
	if got := b.last().AllowedModels; len(got) != 1 || got[0] != "local" {
		t.Errorf("alias may run on %v, want only the free model", got)
	}

	// Usage is priced as it is everywhere else: under the rate in force now.
	must(t, b.s.SetModelPricing("local", 10_000_000, 0, BasisEstimated))
	b.want("sk", "chat", 429)
	must(t, b.s.SetKeyBudget(HashSecret("sk"), Budget{DayCost: ptr(0)}))
	must(t, b.s.DeleteModelPricing("local"))
	b.want("sk", "local", 200)
	if w := b.want("sk", "paid", 429); w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), "is 0") {
		t.Errorf("a budget of 0 promised to reset: %v %s", w.Header(), w.Body)
	}
}

func TestBudget_ResetsAndClockChanges(t *testing.T) {
	b := newBudgetRouter(t)
	must(t, b.s.SetKeyBudget(HashSecret("sk"), Budget{DayTokens: ptr(100), MonthTokens: ptr(200)}))
	b.at("2026-12-30 23:59")
	b.want("sk", "local", 200)
	b.want("sk", "local", 429)
	b.at("2026-12-31 00:00")
	b.want("sk", "local", 200)
	// Set back over midnight, the clock finds the day it left still used up.
	b.at("2026-12-30 23:58")
	if msg := b.want("sk", "local", 429).Body.String(); !strings.Contains(msg, "2027-01-01") {
		t.Errorf("the longer-lasting limit is not the one reported: %s", msg)
	}
	b.at("2026-12-31 12:00")
	b.want("sk", "local", 429)
	b.at("2027-01-01 00:00")
	b.want("sk", "local", 200)
	// Far ahead and back again.
	b.at("2031-05-05 00:00")
	b.want("sk", "local", 200)
	b.at("2027-01-01 01:00")
	b.want("sk", "local", 429)
	b.s.ledger.prune(b.s.now())
	b.want("sk", "local", 429)
}

func TestBudget_SurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := LoadState(path)
	must(t, err)
	must(t, s.AddUser(User{Username: "bob", Role: "member"}))
	must(t, s.AddAPIKey(APIKey{Label: "k", Owner: "bob", KeyHash: HashSecret("sk"), CreatedAt: time.Now()}))
	must(t, s.SetOwnerBudget("bob", Budget{MonthTokens: ptr(100)}))
	rec := NewUsageRecorder(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec.RecordUsage("m", "bob", "bob/k", 60, 0, 40)
	// Counted before it is written out.
	if got, _, _, err := s.WithinBudget("sk", []string{"m"}); err != nil || len(got) != 0 {
		t.Errorf("unflushed usage not counted: %v %v", got, err)
	}
	rec.Close()
	s.db.Close()
	s, err = LoadState(path)
	must(t, err)
	defer s.db.Close()
	if got, reason, _, err := s.WithinBudget("sk", []string{"m"}); err != nil || len(got) != 0 || reason == "" {
		t.Errorf("after a restart: %v %q %v", got, reason, err)
	}
	u := s.spend(ownerSubject("bob"), nil)
	if u.DayTokens != 100 || u.MonthTokens != 100 {
		t.Errorf("after a restart: %+v", u)
	}
}

func TestBudget_NeedsNoQueryAndFailsClosed(t *testing.T) {
	b := newBudgetRouter(t)
	must(t, b.s.SetOwnerBudget("bob", Budget{DayCost: ptr(1e12)}))
	b.want("sk", "paid", 200)
	b.s.db.r.Close()
	b.want("sk", "paid", 200)
	c := b.s.cached()
	c.budgets.Store(nil)
	if w := b.want("sk", "paid", 503); strings.Contains(w.Body.String(), "sql") {
		t.Errorf("internal error shown: %s", w.Body)
	}
}

// Leaving before the end does not make an answer free, alone or with an
// identical request beside it.
func TestBudget_LeavingEarlyIsCounted(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, second := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t coalesced=%t", stream, second), func(t *testing.T) {
				b := newBudgetRouter(t)
				must(t, b.s.SetRequestOpt("reqopt.coalesce", true))
				must(t, b.s.SetKeyBudget(HashSecret("sk"), Budget{DayTokens: ptr(200)}))
				half := make(chan types.InferenceRequest, 2)
				b.respond = func(req types.InferenceRequest) {
					b.store.Send(types.ChunkMsg{Type: "chunk", RequestID: req.ID, Model: "local", Delta: strings.Repeat("word ", 200)})
					half <- req
				}
				ctx, leave := context.WithCancel(t.Context())
				ctx2, leave2 := context.WithCancel(t.Context())
				defer leave2()
				var wg sync.WaitGroup
				wg.Go(func() { b.request(ctx, "sk", "local", stream) })
				req := <-half
				if second {
					wg.Go(func() { b.request(ctx2, "sk", "local", stream) })
					time.Sleep(50 * time.Millisecond) // for it to join
				}
				leave()
				time.Sleep(50 * time.Millisecond)
				leave2()
				time.Sleep(50 * time.Millisecond)
				b.store.Send(types.ChunkMsg{Type: "chunk", RequestID: req.ID, Model: "local", Delta: "more"})
				wg.Wait()
				deadline := time.Now().Add(2 * time.Second)
				for b.s.spend("key:bob/k", nil).DayTokens == 0 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if got := b.s.spend("key:bob/k", nil).DayTokens; got < 250 || got > 270 {
					t.Errorf("counted %d tokens, want about 258", got)
				}
				b.respond = nil
				b.want("sk", "local", 429)
			})
		}
	}
}

// Two identical requests run once and are counted once; both need a budget.
func TestBudget_CoalescedRequests(t *testing.T) {
	b := newBudgetRouter(t)
	must(t, b.s.SetRequestOpt("reqopt.coalesce", true))
	must(t, b.s.AddAPIKey(APIKey{Label: "spent", Owner: "bob", KeyHash: HashSecret("spent"), CreatedAt: time.Now()}))
	must(t, b.s.SetKeyBudget(HashSecret("spent"), Budget{DayTokens: ptr(0)}))
	got := make(chan types.InferenceRequest, 1)
	b.respond = func(req types.InferenceRequest) { got <- req }
	var wg sync.WaitGroup
	wg.Go(func() { b.want("sk", "local", 200) })
	req := <-got
	b.want("spent", "local", 429) // would have joined it
	wg.Go(func() { b.want("sk", "local", 200) })
	time.Sleep(50 * time.Millisecond)
	b.answer(req, 100)
	wg.Wait()
	if n := b.s.spend(ownerSubject("bob"), nil).DayTokens; n != 100 {
		t.Errorf("counted %d tokens, want 100", n)
	}
}

// A backend that reports no usage is counted by estimate.
func TestBudget_NoUsageReport(t *testing.T) {
	b := newBudgetRouter(t)
	b.respond = func(req types.InferenceRequest) {
		b.store.Send(types.ChunkMsg{Type: "chunk", RequestID: req.ID, Model: "local", Delta: strings.Repeat("word ", 80), Done: true})
	}
	for _, stream := range []bool{true, false} {
		before := b.s.spend(ownerSubject("bob"), nil).DayTokens
		b.request(t.Context(), "sk", "local", stream)
		if got := b.s.spend(ownerSubject("bob"), nil).DayTokens - before; got != 108 {
			t.Errorf("stream=%t: counted %d tokens, want 108", stream, got)
		}
	}
}

// --- Portal ---

func budgetPortal(t *testing.T) *Admin {
	a, _ := connTestAdmin(t)
	for name, role := range map[string]string{"root": "owner", "adm": "admin", "op": "operator", "bob": "member", "eve": "member", "lead": "member"} {
		must(t, a.state.AddUser(User{Username: name, Role: "member"}))
		must(t, a.state.Bind(RoleBinding{Principal: userPrincipal(name), Role: role}))
	}
	_, err := a.state.CreateTeam("ops", "Ops", "", "")
	must(t, err)
	must(t, a.state.AddTeamMember("ops", "lead", true))
	must(t, a.state.AddAPIKey(APIKey{Label: "k", Owner: "bob", KeyHash: "h-bob", CreatedAt: time.Now()}))
	must(t, a.state.AddAPIKey(APIKey{Label: "k", Owner: "team:ops", KeyHash: "h-ops", CreatedAt: time.Now()}))
	return a
}

// submitAs sends a form through the real routes, signed in as username.
func submitAs(t *testing.T, a *Admin, username, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	sid := a.sessions.create(username)
	a.sessions.setCSRF(sid, "tok")
	form.Set("_csrf", "tok")
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
	r.RemoteAddr = username + ":1" // its own rate limit
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func TestBudgetPermissions(t *testing.T) {
	a := budgetPortal(t)
	stored := func(subject string) Budget {
		all, err := a.state.cachedBudgets()
		must(t, err)
		return all[subject]
	}
	for _, c := range []struct {
		who, path, field, target, subject string
		ok                                bool
	}{
		{"bob", "/portal/api-keys/budget", "key_hash", "h-bob", "key:h-bob", true},
		{"eve", "/portal/api-keys/budget", "key_hash", "h-bob", "key:h-bob", false},
		{"lead", "/portal/api-keys/budget", "key_hash", "h-ops", "key:h-ops", true},
		{"op", "/portal/api-keys/budget", "key_hash", "h-bob", "key:h-bob", false},
		{"adm", "/portal/api-keys/budget", "key_hash", "h-bob", "key:h-bob", true},
		{"bob", "/portal/budgets/owner", "owner", "bob", "owner:bob", false},
		{"lead", "/portal/budgets/owner", "owner", "team:ops", "owner:team:ops", false},
		{"op", "/portal/budgets/owner", "owner", "bob", "owner:bob", false},
		{"adm", "/portal/budgets/owner", "owner", "bob", "owner:bob", true},
		{"adm", "/portal/budgets/owner", "owner", "team:ops", "owner:team:ops", true},
		{"adm", "/portal/budgets/owner", "owner", "root", "owner:root", false},
		{"adm", "/portal/budgets/owner", "owner", "nobody", "owner:nobody", false},
		{"root", "/portal/budgets/owner", "owner", "root", "owner:root", true},
	} {
		must(t, a.state.setBudget(c.subject, Budget{}))
		w := submitAs(t, a, c.who, c.path, url.Values{c.field: {c.target}, "day_tokens": {"5,000"}, "month_cost": {"2.5"}})
		b := stored(c.subject)
		if saved := b.DayTokens != nil && *b.DayTokens == 5000 && *b.MonthCost == 2_500_000; saved != c.ok {
			t.Errorf("%s setting %s: status %d, stored %v, want allowed=%t", c.who, c.subject, w.Code, b, c.ok)
		}
	}
	log, err := a.state.GetAuditLog(50)
	must(t, err)
	var seen []string
	for _, e := range log {
		seen = append(seen, e.Actor+" "+e.Action+" "+e.Target)
	}
	for _, want := range []string{"bob api_key.budget bob/k= tokens/day=5000 cost/month=2.5", "adm owner.budget team:ops: tokens/day=5000 cost/month=2.5"} {
		if !strings.Contains(strings.Join(seen, "\n"), want) {
			t.Errorf("no audit entry %q in:\n%s", want, strings.Join(seen, "\n"))
		}
	}
}

func TestBudgetFormRefusesNonsense(t *testing.T) {
	a := budgetPortal(t)
	must(t, a.state.SetKeyBudget("h-bob", Budget{DayTokens: ptr(7)}))
	for _, form := range []url.Values{
		{"day_tokens": {"-1"}}, {"day_tokens": {"1.5"}}, {"day_tokens": {"many"}}, {"day_tokens": {"99999999999999999999"}},
		{"day_cost": {"-0.01"}}, {"day_cost": {"NaN"}}, {"month_cost": {"Inf"}}, {"month_cost": {"1e30"}},
	} {
		form.Set("key_hash", "h-bob")
		if w := submitAs(t, a, "bob", "/portal/api-keys/budget", form); !strings.Contains(w.Body.String(), "Budget not changed") {
			t.Errorf("%v accepted: %d", form, w.Code)
		}
	}
	all, _ := a.state.cachedBudgets()
	if b := all["key:h-bob"]; b.DayTokens == nil || *b.DayTokens != 7 {
		t.Errorf("budget changed by a refused form: %v", b)
	}
	submitAs(t, a, "bob", "/portal/api-keys/budget", url.Values{"key_hash": {"h-bob"}})
	all, _ = a.state.cachedBudgets()
	if len(all) != 0 {
		t.Errorf("blank fields left a budget: %v", all)
	}
}

func TestBudgetGoesWithItsOwner(t *testing.T) {
	a := budgetPortal(t)
	must(t, a.state.SetOwnerBudget("bob", Budget{DayTokens: ptr(1)}))
	must(t, a.state.SetKeyBudget("h-bob", Budget{DayTokens: ptr(1)}))
	must(t, a.state.SetOwnerBudget("team:ops", Budget{DayTokens: ptr(1)}))
	must(t, a.state.SetKeyBudget("h-ops", Budget{DayTokens: ptr(1)}))
	must(t, a.state.UpdateUser("bob", func(u *User) { u.Disabled = true }))
	must(t, a.state.DeleteUser("root", "bob"))
	must(t, a.state.DeleteTeam("ops"))
	all, err := a.state.cachedBudgets()
	must(t, err)
	if len(all) != 0 {
		t.Errorf("budgets outlived their owners: %v", all)
	}
}

func TestBudgetIsShownToThoseWhoMaySeeUsage(t *testing.T) {
	a := budgetPortal(t)
	must(t, a.state.SetKeyBudget("h-bob", Budget{DayTokens: ptr(50_000)}))
	must(t, a.state.SetOwnerBudget("bob", Budget{MonthCost: ptr(5_000_000)}))
	must(t, a.state.SetOwnerBudget("team:ops", Budget{MonthTokens: ptr(70_000)}))
	a.state.ledger.record(time.Now(), "bob", "bob/k", "m", tokenCount{prompt: 12_000, completion: 345})
	page := func(who, path string) string {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.sessions.create(who)})
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w.Body.String()
	}
	for _, c := range []struct {
		who, path, text string
		shown           bool
	}{
		{"bob", "/portal/api-keys", "12,345 of 50,000", true},
		{"bob", "/portal/api-keys", "0.00 of 5.00", true},
		{"eve", "/portal/api-keys", "50,000", false},
		{"adm", "/portal/settings", "0.00 of 5.00", true},
		{"adm", "/portal/settings", `action="/portal/budgets/owner#tab-users"`, true},
		{"op", "/portal/settings", "/portal/budgets/owner", false},
		{"lead", "/portal/teams", "0 of 70,000", true},
		{"lead", "/portal/teams", "/portal/budgets/owner", false},
		{"adm", "/portal/teams", "/portal/budgets/owner", true},
		{"bob", "/portal/teams", "70,000", false},
	} {
		if got := strings.Contains(page(c.who, c.path), c.text); got != c.shown {
			t.Errorf("%s on %s: %q shown=%t, want %t", c.who, c.path, c.text, got, c.shown)
		}
	}
}

func TestBudgetFieldsRoundTrip(t *testing.T) {
	for in, want := range map[string]string{"": "", "0": "0", "2.50": "2.5", "1,200": "1200", "0.000001": "0.000001", "10": "10"} {
		n, err := parseAmount(in)
		must(t, err)
		if got := formatAmount(n); got != want {
			t.Errorf("amount %q shown as %q, want %q", in, got, want)
		}
	}
}
