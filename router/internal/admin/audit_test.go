package admin

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
	"llmesh/router/internal/hub"
)

// Audit reproductions. Each fails while the defect it describes is there.

type perfBridge struct{ rec *PerfRecorder }

func (b perfBridge) RecordPerf(s hub.PerfSample) {
	b.rec.RecordPerf(PerfSample{Owner: s.Owner, KeyLabel: s.KeyLabel, Model: s.Model, Client: s.Client,
		QueueMS: s.QueueMS, TotalMS: s.TotalMS, TTFTMS: s.TTFTMS, PrefillMS: s.PrefillMS, PrefillTokens: s.PrefillTokens,
		DecodeMS: s.DecodeMS, DecodeTokens: s.DecodeTokens, PromptTokens: s.PromptTokens, CachedTokens: s.CachedTokens, FromBackend: s.FromBackend})
}

// A member's own worker reports absurd token counts for two requests.
func TestAudit_WorkerTokensBreakPerfTotals(t *testing.T) {
	a := budgetPortal(t)
	h := a.hub
	rec := NewPerfRecorder(a.state, a.log)
	h.Perf = perfBridge{rec}
	for i, name := range []string{"gpu1", "gpu2"} {
		conn := dialClientWithModels(t, h, name, "bob", "tok-"+name, "m")
		var id string
		waitFor(t, func() bool {
			for _, c := range h.Clients() {
				if c.Name == name && len(c.Models) > 0 {
					id = c.ID
				}
			}
			return id != ""
		})
		rid := fmt.Sprint("r", i)
		if !h.TrackJob(id, types.InferenceRequest{ID: rid, Owner: "bob", APIKeyLabel: "bob/k", Model: "m", EnqueuedAt: time.Now()}) {
			t.Fatal("not tracked")
		}
		must(t, conn.WriteJSON(map[string]any{"type": "chunk", "request_id": rid, "done": true,
			"usage": map[string]any{"prompt_tokens": int64(math.MaxInt64 - 5), "completion_tokens": 1}}))
		waitFor(t, func() bool { return len(h.AllInFlightJobs()) == 0 })
	}
	time.Sleep(100 * time.Millisecond)
	rec.Close()
	now := time.Now()
	_, err := a.state.PerfTotals(now.Add(-24*time.Hour), now.Add(time.Hour), nil)
	t.Log("PerfTotals:", err)
	r := httptest.NewRequest("GET", "/portal/api/perf", nil)
	r.AddCookie(signIn(a, "root"))
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if err != nil || w.Code != 200 {
		t.Errorf("an owner's performance chart: %d %s", w.Code, w.Body)
	}
}

// Two writers reload the engine; the slower read may be stored last.
func TestAudit_ReloadAuthzStaleEngine(t *testing.T) {
	s := newTestState(t)
	must(t, s.AddUser(User{Username: "bob", Role: "member"}))
	var bad, unenforced int
	const rounds = 150
	for i := range rounds {
		p := authz.Policy{ID: "deny-x", Name: "x", Effect: authz.Deny, Enabled: i%2 == 0, Actions: []string{"model.use"},
			Resource: authz.ResourceMatcher{Type: "model", IDs: []string{"x"}}}
		var wg sync.WaitGroup
		wg.Go(func() { must(t, s.SavePolicy(p, "root")) })
		wg.Go(func() { must(t, s.AddUser(User{Username: fmt.Sprint("u", i), Role: "member"})) })
		wg.Wait()
		subj, _ := s.SubjectFor("bob")
		got := s.Authz().Can(authz.Request{Subject: subj, Action: "model.use", Resource: authz.Resource{Type: "model", ID: "x"}})
		if got != !p.Enabled {
			bad++
			if got {
				unenforced++
			}
			s.ReloadAuthz()
		}
	}
	if bad > 0 {
		t.Errorf("in %d of %d rounds the engine in use did not match the stored policies after every write had returned; in %d of them a saved deny was not enforced", bad, rounds, unenforced)
	}
}

// A client connecting as its token is revoked, using the same steps as main.
func TestAudit_RevokeWhileConnecting(t *testing.T) {
	a := budgetPortal(t)
	s, h := a.state, a.hub
	h.TokenActive = s.ClientTokenActive
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct, ok := s.LookupActiveClientToken(r.Header.Get("X-Tok"))
		if !ok {
			http.Error(w, "unauthorized", 401)
			return
		}
		h.ServeWS(w, r, ct.Name, ct.Owner, ct.TokenHash, s.ReservedSlotsFor(ct.TokenHash))
	}))
	defer srv.Close()
	const rounds = 60
	survived, open := 0, 0
	for i := range rounds {
		tok := fmt.Sprint("secret-", i)
		hash := HashSecret(tok)
		must(t, s.AddClientToken(ClientToken{Name: fmt.Sprint("c", i), Owner: "bob", TokenHash: hash, CreatedAt: time.Now()}))
		must(t, s.SetClientSharing(hash, authz.Sharing{Mode: authz.SharePrivate}))
		var conn *websocket.Conn
		var wg sync.WaitGroup
		wg.Go(func() {
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), http.Header{"X-Tok": {tok}})
			if err == nil {
				conn = c
			}
		})
		wg.Go(func() {
			time.Sleep(time.Duration(i%30) * 40 * time.Microsecond)
			submitAs(t, a, "bob", "/portal/clients/revoke", url.Values{"token_hash": {hash}})
		})
		wg.Wait()
		// Long enough for a close that did reach the connection to take effect.
		for w := 0; w < 40 && h.IsConnected(hash); w++ {
			time.Sleep(10 * time.Millisecond)
		}
		if _, ok := s.LookupClientTokenByHash(hash); ok {
			t.Fatal("not revoked")
		}
		if h.IsConnected(hash) {
			survived++
			if s.PairClient("eve", "bob", hash).Allowed {
				open++
			}
		}
		if conn != nil {
			conn.Close()
		}
	}
	if survived > 0 {
		t.Errorf("%d of %d clients stayed connected after their token was revoked; %d of those, all private, now serve other users", survived, rounds, open)
	}
}

// Whoever gets a deleted person's name gets what was theirs.
func TestAudit_ReusedUsername(t *testing.T) {
	s := budgetPortal(t).state
	must(t, s.AddClientToken(ClientToken{Name: "gpu", Owner: "eve", TokenHash: "c-eve", CreatedAt: time.Now()}))
	must(t, s.SetClientSharing("c-eve", authz.Sharing{Mode: authz.ShareOpen, With: []string{"user:bob"}}))
	must(t, s.SavePolicy(authz.Policy{ID: "bob-paid", Name: "p", Effect: authz.Allow, Enabled: true, Actions: []string{"model.use"},
		Subject: authz.SubjectMatcher{IDs: []string{"user:bob"}}, Resource: authz.ResourceMatcher{Type: "model", IDs: []string{"paid"}}}, "root"))
	must(t, s.DeletePolicy("models-default"))
	must(t, s.SetDisabledBy("bob", true, ""))
	must(t, s.DeleteUser("root", "bob"))
	add := func() error { return s.AddUser(User{Username: "bob", Role: "member"}) }
	if err := add(); err == nil || !strings.Contains(err.Error(), "bob-paid") {
		t.Fatalf("a new bob was allowed though a policy names the old one: %v", err)
	}
	if u, err := s.ProvisionOIDCUser("bob", "member", oauthIdentity{ID: "x", Label: "x"}); err != nil || u.Username == "bob" {
		t.Fatalf("signing in through the provider made %q: %v", u.Username, err)
	}
	must(t, s.DeletePolicy("bob-paid"))
	if err := add(); err == nil || !strings.Contains(err.Error(), "eve/gpu") {
		t.Fatalf("a new bob was allowed though a client is shared with the old one: %v", err)
	}
	must(t, s.SetClientSharing("c-eve", authz.Sharing{Mode: authz.ShareOpen}))
	must(t, add())
}

// role.manage alone should not reach roles stronger than its holder.
func TestAudit_RoleManagerStripsOthers(t *testing.T) {
	a := budgetPortal(t)
	s := a.state
	must(t, s.SaveRole(authz.Role{ID: "role-clerk", Permissions: []string{"role.manage"}}))
	must(t, s.SaveRole(authz.Role{ID: "security", Permissions: []string{"audit.view", "policy.manage", "user.manage"}}))
	must(t, s.SaveRole(authz.Role{ID: "contractor", Permissions: []string{"model.use"}}))
	must(t, s.Bind(RoleBinding{Principal: "user:eve", Role: "role-clerk"}))
	must(t, s.Bind(RoleBinding{Principal: "user:bob", Role: "security"}))
	must(t, s.Bind(RoleBinding{Principal: "user:eve", Role: "contractor"}))
	must(t, s.SavePolicy(authz.Policy{ID: "no-paid", Name: "p", Effect: authz.Deny, Enabled: true, Actions: []string{"model.use"},
		Subject: authz.SubjectMatcher{Roles: []string{"contractor"}}, Resource: authz.ResourceMatcher{Type: "model", IDs: []string{"paid"}}}, "root"))
	paid := func() bool {
		subj, _ := s.SubjectFor("eve")
		return s.Authz().Can(authz.Request{Subject: subj, Action: "model.use", Resource: authz.Resource{Type: "model", ID: "paid"}})
	}
	if paid() {
		t.Fatal("deny does not hold to begin with")
	}
	// The guarded way is refused.
	if w := submitAs(t, a, "eve", "/portal/settings/users/roles/remove", url.Values{"username": {"bob"}, "role": {"security"}}); w.Code != 403 {
		t.Fatal("remove:", w.Code)
	}
	submitAs(t, a, "eve", "/portal/settings/roles", url.Values{"id": {"security"}, "name": {"x"}, "perm": {"role.manage"}})
	roles, _ := s.CustomRoles()
	for _, r := range roles {
		if r.ID == "security" && len(r.Permissions) == 1 {
			t.Error("a role clerk rewrote a role carrying permissions they do not hold:", r.Permissions)
		}
	}
	submitAs(t, a, "eve", "/portal/settings/roles/delete", url.Values{"id": {"security"}})
	if len(bindingRoles(t, s, "user:bob")) < 2 {
		t.Error("a role clerk deleted it and took it from its holder")
	}
	submitAs(t, a, "eve", "/portal/settings/roles/delete", url.Values{"id": {"contractor"}})
	if paid() {
		t.Error("deleting the role a deny rule names lifted the rule for the clerk")
	}
}

// Signing in while a mapped team is disabled costs its maintainer the role.
func TestAudit_DisabledTeamSync(t *testing.T) {
	a, _ := oidcPolicyAdmin(t, syncDoc("s1", []string{"llmesh-user"}, []string{"research-staff"}, nil), OIDCConfig{})
	addTestUser(t, a, "root", "admin")
	a.state.CreateTeam("research", "", "", "root")
	p := zitadelSyncPolicy()
	p.TeamMap = map[string]string{"research-staff": "research"}
	p.Issuer = testOIDCIssuer
	must(t, a.state.SetOIDC(p))
	oidcSignIn(t, a)
	must(t, a.state.AddTeamMember("research", "alice", true)) // appointed by an admin
	oidcSignIn(t, a)
	maint := func() bool {
		ms, _ := a.state.TeamMembers("research")
		for _, m := range ms {
			if m.Username == "alice" {
				return m.Maintainer
			}
		}
		return false
	}
	if !maint() {
		t.Fatal("ordinary sign-in demotes")
	}
	must(t, a.state.SetTeamDisabled("research", true))
	oidcSignIn(t, a)
	must(t, a.state.SetTeamDisabled("research", false))
	if !maint() {
		t.Error("a sign-in while the team was disabled demoted its maintainer")
	}
}

// Two owners disable each other at once.
func TestAudit_MutualDisable(t *testing.T) {
	none := 0
	for range 40 {
		a := budgetPortal(t)
		s := a.state
		must(t, s.Unbind(RoleBinding{Principal: "user:adm", Role: "admin"}))
		must(t, s.AddUser(User{Username: "root2", Role: "member"}))
		must(t, s.Bind(RoleBinding{Principal: "user:root2", Role: "owner"}))
		send := func(who, target string) {
			sid := a.sessions.create(who)
			a.sessions.setCSRF(sid, "tok")
			r := httptest.NewRequest("POST", "/portal/settings/users/disable", strings.NewReader(url.Values{"username": {target}, "_csrf": {"tok"}}.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
			a.ServeHTTP(httptest.NewRecorder(), r)
		}
		var wg sync.WaitGroup
		wg.Go(func() { send("root", "root2") })
		wg.Go(func() { send("root2", "root") })
		wg.Wait()
		if s.otherActivePrivileged("") == 0 {
			none++
		}
	}
	if none > 0 {
		t.Errorf("in %d of 40 rounds the router was left with no enabled owner or admin", none)
	}
}

// A router started once before its old state.json was in place.
func TestAudit_ImportAfterFirstStart(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadState(filepath.Join(dir, "state.json"))
	must(t, err)
	s.db.Close()
	must(t, os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"users":[{"username":"boss","password_hash":"x","role":"admin"}]}`), 0o600))
	s, err = LoadState(filepath.Join(dir, "state.json"))
	must(t, err)
	defer s.db.Close()
	if _, ok := s.LookupUser("boss"); !ok {
		t.Fatal("not imported")
	}
	if !s.isPrivileged("boss") {
		t.Errorf("the imported admin has no role (%v) and setup is closed (%v)", bindingRoles(t, s, "user:boss"), !s.NeedsSetup())
	}
}

// A member's worker that keeps renaming its model.
func TestAudit_WebhookFlood(t *testing.T) {
	a := budgetPortal(t)
	id, err := a.state.SaveWebhook(Webhook{Name: "ops", URL: "http://192.0.2.1/", Format: FormatJSON, Secret: newWebhookSecret(), Enabled: true, Events: []string{EventModelAvailable, EventBudgetReached}})
	must(t, err)
	n := 0
	w := newWebhookWatcher(a.webhooks, func() map[string][]string {
		ms := make([]string, 250)
		for i := range ms {
			ms[i] = fmt.Sprintf("m-%d-%d", n, i)
		}
		n++
		return map[string][]string{"bob/gpu": ms}
	})
	now := time.Now()
	a.webhooks.now = func() time.Time { return now }
	for range 5 {
		w.save(w.checkFleet)
		now = now.Add(2 * time.Minute)
	}
	t.Logf("stored state after 5 registrations of 250 names: %d entries, %d bytes", len(w.said.Models), len(a.state.setting(watchStateKey)))
	a.webhooks.Emit(EventBudgetReached, "budget", nil)
	d, _ := a.state.deliveries(id, `type = ?`, EventBudgetReached)
	if len(d) == 0 {
		t.Error("one member's worker filled the queue, and a budget event was dropped")
	}
	if len(w.said.Models) > 500 {
		t.Error("names that are gone are remembered for good:", len(w.said.Models))
	}
}

func fillLog(t testing.TB, s *State, n int, ago time.Duration) {
	base := time.Now().Add(-ago)
	for done := 0; done < n; {
		as := make([]types.Attempt, 0, 20000)
		for i := 0; i < 20000 && done < n; i++ {
			at := attempt(0, fmt.Sprint("model-", done%5), "bob/gpu", []string{"bob", "eve"}[done%2], 50, 100)
			at.At, at.RequestID = base.Add(time.Duration(done)*time.Millisecond), fmt.Sprintf("%032d", done)
			as = append(as, at)
			done++
		}
		must(t, s.addAttempts(as))
	}
}

// What a worker says a finish reason is goes into the log at any length.
func TestAudit_FinishReasonSize(t *testing.T) {
	a := budgetPortal(t)
	l := NewRequestLog(a.state, 30, a.log)
	a.hub.Attempts = l
	conn := dialClientWithModels(t, a.hub, "g", "bob", "tg", "m")
	var id string
	waitFor(t, func() bool {
		for _, c := range a.hub.Clients() {
			if len(c.Models) > 0 {
				id = c.ID
			}
		}
		return id != ""
	})
	a.hub.TrackJob(id, types.InferenceRequest{ID: "r", Owner: "bob", Model: "m", EnqueuedAt: time.Now()})
	must(t, conn.WriteJSON(map[string]any{"type": "chunk", "request_id": "r", "done": true, "finish_reason": strings.Repeat("x", 10<<20)}))
	waitFor(t, func() bool { return len(a.hub.AllInFlightJobs()) == 0 })
	time.Sleep(50 * time.Millisecond)
	l.Close()
	var n int
	must(t, a.state.db.QueryRow(`SELECT MAX(LENGTH(finish)) FROM request_log`).Scan(&n))
	if n > 1000 {
		t.Errorf("one row holds a finish reason of %d bytes", n)
	}
}

// --- Invariants that held ---

// Whatever a token carries, it never does what its owner could not, and never
// what it was not given.
func TestAudit_InvTokenWithinOwner(t *testing.T) {
	a := budgetPortal(t)
	must(t, a.state.SavePolicy(authz.Policy{ID: "nt", Name: "n", Effect: authz.Deny, Enabled: true, Actions: []string{"key.manage"},
		Condition: mustCond(t, `{"eq": ["context.credential_kind", "token"]}`)}, "root"))
	owners := []string{"", "bob", "eve", "root", "team:ops", "team:gone"}
	var perms []authz.Permission
	for _, g := range permissionGroups() {
		for _, n := range g.Permissions {
			p, _ := authz.ParsePermission(n)
			perms = append(perms, p)
		}
	}
	n, allowed := 0, 0
	for _, who := range []string{"root", "adm", "op", "bob", "eve", "lead"} {
		session := asUser(t, a, who)
		for _, p := range perms {
			tok := session.WithContext(context.WithValue(session.Context(), ctxPortalToken, &PortalToken{Permissions: []authz.Permission{p}}))
			for _, action := range authz.Actions() {
				typ, _, _ := strings.Cut(action, ".")
				for _, o := range owners {
					res := ownedResource(typ, "x", o)
					n++
					if a.can(tok, action, res) {
						allowed++
						if !a.can(session, action, res) || p.Action != action || action == "key.manage" {
							t.Fatalf("%s with %v may %s on %q", who, p, action, o)
						}
					}
				}
			}
		}
	}
	t.Log(n, "questions,", allowed, "allowed")
}

// After any run of changes made one at a time, what is cached answers as a
// state freshly opened on the same file does.
func TestAudit_InvCachesFollowWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := LoadState(path)
	must(t, err)
	defer s.db.Close()
	rng := rand.New(rand.NewPCG(1, 2))
	users, teams := []string{"a", "b", "c"}, []string{"t1", "t2"}
	owners := []string{"a", "b", "c", "team:t1", "team:t2"}
	models := []string{"m1", "m2", "x1"}
	pick := func(l []string) string { return l[rng.IntN(len(l))] }
	for step := range 400 {
		u, tm := pick(users), pick(teams)
		switch rng.IntN(16) {
		case 0:
			s.AddUser(User{Username: u, Role: "member"})
		case 1:
			s.SetDisabledBy(u, true, "")
		case 2:
			s.SetDisabledBy(u, false, "")
		case 3:
			s.SetDisabledBy(u, true, "")
			s.DeleteUser("root", u)
		case 4:
			s.CreateTeam(tm, "", "", "")
		case 5:
			s.SetTeamDisabled(tm, rng.IntN(2) == 0)
		case 6:
			s.DeleteTeam(tm)
		case 7:
			s.AddTeamMember(tm, u, rng.IntN(2) == 0)
		case 8:
			s.RemoveTeamMember(tm, u)
		case 9:
			s.SavePolicy(authz.Policy{ID: pick([]string{"p", "q"}), Name: "p", Effect: []authz.Effect{authz.Allow, authz.Deny}[rng.IntN(2)], Enabled: rng.IntN(3) > 0,
				Actions: []string{"model.use"}, Subject: authz.SubjectMatcher{Teams: []string{tm}}, Resource: authz.ResourceMatcher{Type: "model", IDs: []string{"m*"}}}, "")
		case 10:
			s.DeletePolicy(pick([]string{"p", "q"}))
		case 11, 12:
			o := pick(owners)
			k := APIKey{Label: "k", Owner: o, KeyHash: HashSecret("k-" + o), CreatedAt: time.Now()}
			if rng.IntN(2) == 0 {
				k.Scope.Models = []string{pick(models)}
			}
			s.AddAPIKey(k)
		case 13:
			s.RevokeAPIKey("", HashSecret("k-"+pick(owners)), true)
		case 14:
			o := pick(users)
			s.AddClientToken(ClientToken{Name: "c", Owner: o, TokenHash: "c-" + o, CreatedAt: time.Now()})
			s.SetClientSharing("c-"+o, authz.Sharing{Mode: []authz.SharingMode{authz.SharePrivate, authz.ShareOpen}[rng.IntN(2)], With: []string{"team:" + tm}})
		case 15:
			b := int64(rng.IntN(2))
			s.setBudget(ownerSubject(pick(owners)), Budget{DayTokens: &b})
		}
		answers := func(s *State) string {
			var b strings.Builder
			for _, o := range owners {
				key := "k-" + o
				ok, _ := s.AuthorizeModels(key, "", "", "", models, nil)
				in, _, _, _ := s.WithinBudget(key, models)
				fmt.Fprint(&b, o, s.ValidAPIKey(key), ok, in)
				for _, c := range users {
					fmt.Fprint(&b, s.PairClient(o, c, "c-"+c).Allowed)
				}
			}
			return b.String()
		}
		got := answers(s)
		s.db.w.Exec("PRAGMA wal_checkpoint")
		fresh, err := LoadState(path)
		must(t, err)
		if want := answers(fresh); got != want {
			t.Fatalf("step %d:\n%s\n%s", step, got, want)
		}
		fresh.db.Close()
	}
}

// Reports have connections of their own, so however many are being read, a
// request whose answers are not cached is still admitted.
func TestReportsDoNotHoldUpAdmission(t *testing.T) {
	s := budgetPortal(t).state
	must(t, s.AddAPIKey(APIKey{Label: "live", Owner: "bob", KeyHash: HashSecret("sk-live"), CreatedAt: time.Now()}))
	fillLog(t, s, 10, time.Hour)
	reading, finish := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	for range 2 * readConns {
		wg.Go(func() {
			var once sync.Once
			must(t, s.eachAttempt(attemptFilter{since: time.Now().Add(-2 * time.Hour), until: time.Now()}, "recent", 10, func(*types.Attempt) error {
				once.Do(func() {
					select {
					case reading <- struct{}{}:
					case <-finish:
					}
				})
				<-finish
				return nil
			}))
		})
	}
	for range reportConns {
		<-reading
	}
	s.invalidate()
	done := make(chan bool)
	go func() { done <- s.ValidAPIKey("sk-live") }()
	select {
	case ok := <-done:
		if !ok {
			t.Error("the key was refused")
		}
	case <-time.After(5 * time.Second):
		t.Error("admission waited for reports")
	}
	close(finish)
	wg.Wait()
}

func TestPruneAttempts_InBatches(t *testing.T) {
	s := budgetPortal(t).state
	fillLog(t, s, 2*pruneBatch+10, 40*24*time.Hour)
	fillLog(t, s, pruneBatch+20, time.Hour)
	must(t, s.pruneAttempts(time.Now().AddDate(0, 0, -30), pruneBatch+5))
	var n int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM request_log`).Scan(&n))
	if n != pruneBatch+5 {
		t.Errorf("%d rows left, want %d", n, pruneBatch+5)
	}
}
