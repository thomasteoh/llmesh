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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// receiver is a server that keeps what it is sent and answers with status.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	got    []*http.Request
	bodies []string
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{status: 204}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got, r.bodies = append(r.got, q), append(r.bodies, string(b))
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(r.status)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) answer(status int) { r.mu.Lock(); r.status = status; r.mu.Unlock() }
func (r *receiver) count() int        { r.mu.Lock(); defer r.mu.Unlock(); return len(r.got) }

// hooksAt returns a sender whose clock the test moves.
func hooksAt(t *testing.T, a *Admin) (*Webhooks, *time.Time) {
	now := time.Now()
	a.webhooks = newWebhooks(a.state, "mesh", slog.New(slog.DiscardHandler))
	a.webhooks.now = func() time.Time { return now }
	return a.webhooks, &now
}

func (w *Webhooks) settle() { w.deliverDue(context.Background()); w.wg.Wait() }

func addHook(t *testing.T, a *Admin, h Webhook) Webhook {
	t.Helper()
	h.Secret, h.Enabled = newWebhookSecret(), true
	if h.Name == "" {
		h.Name = "hook"
	}
	if h.Format == "" {
		h.Format = FormatJSON
	}
	if h.Events == nil {
		h.Events = []string{EventModelUnavailable}
	}
	id, err := a.state.SaveWebhook(h)
	if err != nil {
		t.Fatal(err)
	}
	h.ID = id
	return h
}

func deliveryStates(t *testing.T, a *Admin, h Webhook) (out []string) {
	t.Helper()
	ds, err := a.state.WebhookDeliveries(h.ID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		out = append(out, fmt.Sprintf("%s %d %s", d.State, d.Attempts, d.Result))
	}
	return out
}

func TestWebhook_DeliversSignedEvent(t *testing.T) {
	a, r := newTestAdmin(t), newReceiver(t)
	w, now := hooksAt(t, a)
	h := addHook(t, a, Webhook{URL: r.URL + "/in?token=t"})
	w.Emit(EventClientOffline, "not wanted", nil)
	w.Emit(EventModelUnavailable, "Model m is unavailable.", map[string]any{"model": "m"})
	w.settle()
	if r.count() != 1 {
		t.Fatalf("%d requests, want 1", r.count())
	}
	q, body := r.got[0], r.bodies[0]
	var e webhookBody
	if err := json.Unmarshal([]byte(body), &e); err != nil || e.Type != EventModelUnavailable || e.Data["model"] != "m" || e.Router != "mesh" || e.Text == "" || e.ID != q.Header.Get("webhook-id") {
		t.Errorf("body: %v %s", err, body)
	}
	if want := signWebhook(h.Secret, e.ID, fmt.Sprint(now.Unix()), []byte(body)); q.Header.Get("webhook-signature") != want || q.Header.Get("webhook-timestamp") != fmt.Sprint(now.Unix()) {
		t.Errorf("signature %q, want %q", q.Header.Get("webhook-signature"), want)
	}
	if got := deliveryStates(t, a, h); !slices.Equal(got, []string{"delivered 1 answered 204"}) {
		t.Errorf("%q", got)
	}
	w.settle()
	if r.count() != 1 {
		t.Error("sent again")
	}
}

// The example of the Standard Webhooks specification.
func TestWebhook_SignatureMatchesTheStandard(t *testing.T) {
	got := signWebhook("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", []byte(`{"test": 2432232314}`))
	if got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Error(got)
	}
}

func TestWebhook_RetriesThenGivesUp(t *testing.T) {
	a, r := newTestAdmin(t), newReceiver(t)
	w, now := hooksAt(t, a)
	r.answer(302)
	h := addHook(t, a, Webhook{URL: r.URL})
	w.Emit(EventModelUnavailable, "x", nil)
	for i, wait := range append([]time.Duration{0}, webhookRetries...) {
		*now = now.Add(wait - time.Second)
		w.settle()
		if i > 0 && r.count() != i {
			t.Fatalf("tried before its time: %d requests", r.count())
		}
		*now = now.Add(time.Second)
		w.settle()
		if r.count() != i+1 {
			t.Fatalf("after wait %d: %d requests", i, r.count())
		}
	}
	*now = now.Add(24 * time.Hour)
	w.settle()
	if got := deliveryStates(t, a, h); r.count() != 6 || !slices.Equal(got, []string{"failed 6 answered 302, a redirect, which is not followed"}) {
		t.Errorf("%d requests, %q", r.count(), got)
	}
	ids := map[string]bool{}
	for _, q := range r.got {
		ids[q.Header.Get("webhook-id")] = true
	}
	if len(ids) != 1 {
		t.Error("a retry changed the event's id")
	}
}

// A dead receiver holds up only itself, and its address stays out of the results.
func TestWebhook_FailuresAreContained(t *testing.T) {
	a, r := newTestAdmin(t), newReceiver(t)
	w, _ := hooksAt(t, a)
	gone := newReceiver(t)
	gone.Close()
	dead := addHook(t, a, Webhook{Name: "dead", Events: []string{EventModelUnavailable, EventBudgetReached}, URL: gone.URL + "/secret-path"})
	meta := addHook(t, a, Webhook{Name: "meta", URL: "http://169.254.169.254/secret-path"})
	addHook(t, a, Webhook{Name: "live", URL: r.URL})
	w.Emit(EventModelUnavailable, "x", nil)
	w.settle()
	if r.count() != 1 {
		t.Errorf("the working one got %d", r.count())
	}
	for _, h := range []Webhook{dead, meta} {
		got := deliveryStates(t, a, h)
		if len(got) != 1 || !strings.HasPrefix(got[0], "pending 1") || strings.Contains(got[0], "secret-path") {
			t.Errorf("%s: %q", h.Name, got)
		}
	}
	if got := deliveryStates(t, a, meta); !strings.Contains(got[0], "link-local") {
		t.Errorf("%q", got)
	}
	if _, err := a.state.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO webhook_deliveries (webhook_id, event_id, type, body, created_at, next_at, state) SELECT ?, 'e' || i, 'x', '{}', 0, 9e15, 'pending' FROM n`,
		maxPendingDeliveries-2, dead.ID); err != nil {
		t.Fatal(err)
	}
	w.Emit(EventModelUnavailable, "x", nil) // the last of the room isn't for these
	if n := len(deliveryStates(t, a, dead)); n != maxPendingDeliveries-1 {
		t.Errorf("%d waiting, want %d", n, maxPendingDeliveries-1)
	}
	for range 3 {
		w.Emit(EventBudgetReached, "x", nil)
	}
	if n := len(deliveryStates(t, a, dead)); n != maxPendingDeliveries {
		t.Errorf("%d waiting, want at most %d", n, maxPendingDeliveries)
	}
	// Pausing drops what waits; deleting removes it.
	dead.Enabled = false
	a.state.SaveWebhook(dead)
	w.settle()
	if got := deliveryStates(t, a, dead); slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "pending") }) {
		t.Error("a paused webhook still has events waiting")
	}
	a.state.DeleteWebhook(dead.ID)
	if n := len(deliveryStates(t, a, dead)); n != 0 {
		t.Errorf("%d left after deletion", n)
	}
}

func TestWebhook_ChatFormats(t *testing.T) {
	event, _ := json.Marshal(webhookBody{Router: "mesh", Text: "Client <!channel> & @everyone is offline."})
	for format, want := range map[string]string{
		FormatSlack:   `{"text":"mesh: Client \u0026lt;!channel\u0026gt; \u0026amp; @everyone is offline."}`,
		FormatDiscord: `{"allowed_mentions":{"parse":[]},"content":"mesh: Client \u003c!channel\u003e \u0026 @everyone is offline."}`,
	} {
		if got, err := formatWebhook(format, event); err != nil || string(got) != want {
			t.Errorf("%s: %v\ngot  %s\nwant %s", format, err, got, want)
		}
	}
	long, _ := json.Marshal(webhookBody{Text: strings.Repeat("é", 3000)})
	var out struct{ Content string }
	b, _ := formatWebhook(FormatDiscord, long)
	if json.Unmarshal(b, &out); len([]rune(out.Content)) != 2000 {
		t.Errorf("%d characters", len([]rune(out.Content)))
	}
}

// --- The watcher ---

// said returns the texts of a webhook's events, oldest first.
func said(t *testing.T, a *Admin, h Webhook) (out []string) {
	t.Helper()
	ds, err := a.state.WebhookDeliveries(h.ID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		var e webhookBody
		json.Unmarshal(d.Body, &e)
		out = append(out, e.Text)
	}
	slices.Reverse(out)
	return out
}

func everyEvent() (out []string) {
	for _, e := range webhookEvents {
		out = append(out, e.Name)
	}
	return out
}

func TestWatcher_Fleet(t *testing.T) {
	a := newTestAdmin(t)
	hooks, now := hooksAt(t, a)
	h := addHook(t, a, Webhook{URL: "http://127.0.0.1:1", Events: everyEvent()})
	fleet := map[string][]string{"alice/big": {"qwen", "llama"}, "alice/small": {"llama"}}
	w := newWebhookWatcher(hooks, func() map[string][]string { return fleet })
	var seen int
	step := func(after time.Duration, want ...string) {
		t.Helper()
		*now = now.Add(after)
		w.save(w.checkFleet)
		all := said(t, a, h)
		if got := all[seen:]; !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
		seen = len(all)
	}
	step(0, "Client alice/big is online, serving llama, qwen.", "Client alice/small is online, serving llama.", "Model llama is available.", "Model qwen is available.")
	step(time.Hour)
	// A short absence is not news.
	big := fleet["alice/big"]
	delete(fleet, "alice/big")
	step(0)
	step(50 * time.Second)
	fleet["alice/big"] = big
	step(5 * time.Second)
	// A long one is, even if the router restarted in between; llama is still served.
	delete(fleet, "alice/big")
	step(0)
	w = newWebhookWatcher(hooks, func() map[string][]string { return fleet })
	step(0)
	step(time.Minute, "Client alice/big is offline.", "Model qwen is unavailable: no client is serving it.")
	step(time.Hour)
	fleet["alice/big"] = big
	step(0, "Client alice/big is online, serving llama, qwen.", "Model qwen is available.")
}

func TestWatcher_Failing(t *testing.T) {
	a := newTestAdmin(t)
	hooks, now := hooksAt(t, a)
	h := addHook(t, a, Webhook{URL: "http://127.0.0.1:1", Events: everyEvent()})
	w := newWebhookWatcher(hooks, nil)
	add := func(n int, outcome string, status int) {
		at := attempt(0, "m", "c", "root", 1, 1)
		at.At, at.Outcome, at.Status = *now, outcome, status
		a.state.addAttempts(slices.Repeat([]types.Attempt{at}, n))
	}
	add(4, types.OutcomeTimeout, 0)
	add(20, types.OutcomeError, 400) // the callers' own mistakes
	add(20, types.OutcomeStopped, 0)
	w.checkFailing()
	if got := said(t, a, h); len(got) != 0 {
		t.Fatalf("too few to judge by: %q", got)
	}
	add(1, types.OutcomeOK, 0)
	w.checkFailing()
	w.checkFailing()
	*now = now.Add(time.Hour) // nothing is known now, so nothing is said
	w.checkFailing()
	add(3, types.OutcomeOK, 0)
	w.checkFailing()
	want := []string{"Model m is failing: 4 of 5 attempts failed in the last 10 minutes.", "Model m has recovered: 0 of 3 attempts failed in the last 10 minutes."}
	if got := said(t, a, h); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestWatcher_Budgets(t *testing.T) {
	a := newTestAdmin(t)
	hooks, now := hooksAt(t, a)
	*now = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	a.state.now = hooks.now
	a.state.AddUser(User{Username: "bob", Role: "member"})
	a.state.AddAPIKey(APIKey{KeyHash: "h", Label: "k", Owner: "bob"})
	h := addHook(t, a, Webhook{URL: "http://127.0.0.1:1", Events: everyEvent()})
	n := func(v int64) *int64 { return &v }
	a.state.SetOwnerBudget("bob", Budget{DayTokens: n(100)})
	a.state.SetKeyBudget("h", Budget{MonthTokens: n(0)}) // nothing to run out
	w := newWebhookWatcher(hooks, nil)
	use := func(tokens int64) {
		a.state.ledger.record(*now, "bob", "bob/k", "m", tokenCount{prompt: tokens})
	}
	use(99)
	w.save(w.checkBudgets)
	use(1)
	w.save(w.checkBudgets)
	w = newWebhookWatcher(hooks, nil)
	w.save(w.checkBudgets) // already said, before the restart
	first := "The token budget of user bob for today is used up; it resets at 2026-12-11 00:00 UTC."
	if got := said(t, a, h); !slices.Equal(got, []string{first}) {
		t.Fatalf("got %q", got)
	}
	a.state.SetOwnerBudget("bob", Budget{DayTokens: n(150)})
	a.state.SetKeyBudget("h", Budget{MonthTokens: n(120)})
	w.save(w.checkBudgets)
	use(50)
	w.save(w.checkBudgets)
	*now = now.Add(24 * time.Hour)
	w.save(w.checkBudgets)
	want := []string{first, "The token budget of key bob/k for this month is used up; it resets at 2027-01-01 00:00 UTC.", first}
	if got := said(t, a, h); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

// --- The Settings page ---

func postHook(t *testing.T, a *Admin, fn http.HandlerFunc, form url.Values) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/portal/settings/webhooks", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	fn(w, actAs(t, a, r, root))
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return w.Body.String()
}

func TestWebhookPages(t *testing.T) {
	a, r := newTestAdmin(t), newReceiver(t)
	w, _ := hooksAt(t, a)
	a.state.onAudit = w.audited
	form := url.Values{"name": {"ops"}, "url": {r.URL + "/secret-path"}, "format": {"json"}, "event": {EventAudit}}
	page := postHook(t, a, a.handleWebhookSave, form)
	hooks, _ := a.state.Webhooks()
	if len(hooks) != 1 || !strings.Contains(page, hooks[0].Destination()) || strings.Contains(page, "secret-path") {
		t.Fatalf("%+v", hooks)
	}
	h := hooks[0]
	secret := strings.ReplaceAll(h.Secret, "+", "&#43;")
	if !strings.Contains(page, secret) {
		t.Error("the secret is not shown when it is made")
	}
	for name, bad := range map[string]url.Values{
		"taken name": form, "no event": {"name": {"b"}, "url": {r.URL}, "format": {"json"}}, "no address": {"name": {"b"}, "format": {"json"}, "event": {EventAudit}},
		"scheme": {"name": {"b"}, "url": {"file:///etc/passwd"}, "format": {"json"}, "event": {EventAudit}}, "event": {"name": {"b"}, "url": {r.URL}, "format": {"json"}, "event": {"x"}},
		"gone": {"id": {"99"}, "name": {"b"}, "format": {"json"}, "event": {EventAudit}},
	} {
		if page := postHook(t, a, a.handleWebhookSave, bad); !strings.Contains(page, "Webhook not saved") {
			t.Errorf("%s: accepted", name)
		}
	}
	// A blank address keeps the stored one, and the secret is not shown again.
	page = postHook(t, a, a.handleWebhookSave, url.Values{"id": {fmt.Sprint(h.ID)}, "name": {"ops2"}, "url": {""}, "format": {"json"}, "event": {EventAudit, EventBudgetReached}})
	got, _, _ := a.state.Webhook(h.ID)
	if got.Name != "ops2" || got.URL != h.URL || got.Secret != h.Secret || len(got.Events) != 2 || strings.Contains(page, secret) {
		t.Errorf("%+v", got)
	}
	act := func(action string) string {
		return postHook(t, a, a.handleWebhookAction, url.Values{"id": {fmt.Sprint(h.ID)}, "action": {action}})
	}
	if page := act("test"); !strings.Contains(page, "Test delivered to ops2") || r.count() != 1 {
		t.Errorf("test: %d requests", r.count())
	}
	r.answer(500)
	if page := act("test"); !strings.Contains(page, "answered 500") {
		t.Error("a failed test is not reported")
	}
	act("secret")
	if now, _, _ := a.state.Webhook(h.ID); now.Secret == h.Secret {
		t.Error("the secret did not change")
	}
	act("pause")
	if now, _, _ := a.state.Webhook(h.ID); now.Enabled {
		t.Error("not paused")
	}
	act("resume")
	r.answer(200)
	w.settle()
	if last := r.bodies[len(r.bodies)-1]; !strings.Contains(last, `"action":"webhook.resume"`) || strings.Contains(last, "secret-path") {
		t.Errorf("audit event: %s", last)
	}
	act("delete")
	if hooks, _ := a.state.Webhooks(); len(hooks) != 0 {
		t.Error("not deleted")
	}
}
