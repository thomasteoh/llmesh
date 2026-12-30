package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"llmesh/router/internal/authz"
)

func asUser(t *testing.T, a *Admin, username string) *http.Request {
	t.Helper()
	u, ok := a.state.LookupUser(username)
	if !ok {
		t.Fatalf("no user %s", username)
	}
	return actAs(t, a, httptest.NewRequest("GET", "/", nil), u)
}

func postLogin(a *Admin, username, password, ip string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/portal/login",
		strings.NewReader(url.Values{"username": {username}, "password": {password}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = ip + ":1234"
	rr := httptest.NewRecorder()
	a.handleLogin(rr, r)
	return rr
}

func auditActions(t *testing.T, a *Admin) string {
	t.Helper()
	log, err := a.state.GetAuditLog(100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := len(log) - 1; i >= 0; i-- {
		out = append(out, log[i].Action+":"+log[i].Target)
	}
	return strings.Join(out, " | ")
}

// A sign-in link goes to someone else's inbox, so it must not point wherever
// the request that asked for it said.
func TestSignInMailNeedsConfiguredHost(t *testing.T) {
	a, f := newMailTestAdmin(t)
	addTestUser(t, a, "bob", "member")
	a.state.UpdateUser("bob", func(u *User) { u.Email, u.EmailVerified = "bob@example.com", true })
	ask := func() string {
		r := httptest.NewRequest("POST", "/portal/login/magic", strings.NewReader("email=bob%40example.com"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Host = "evil.example"
		rr := httptest.NewRecorder()
		a.handleMagicLinkRequest(rr, r)
		return rr.Body.String()
	}
	a.host = defaultConfiguredHost
	if body := ask(); !strings.Contains(body, "public address") {
		t.Error("the page does not say what is missing")
	}
	a.host = "llm.example.com"
	ask()
	msgs := waitForMessages(t, f, 1)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "http://llm.example.com/portal/login/magic") || strings.Contains(msgs[0], "evil.example") {
		t.Fatalf("messages: %q", msgs)
	}
}

// The portal must evaluate time conditions the way the lockout check does.
func TestTimedPolicyOutsideItsWindow(t *testing.T) {
	a := newTestAdmin(t)
	withRole(t, a, "root", authz.RoleOwner)
	now := time.Now().UTC()
	policy := func(from, to time.Duration) {
		t.Helper()
		var p authz.Policy
		doc := fmt.Sprintf(`{"id":"freeze","name":"freeze","effect":"deny","enabled":true,"actions":["settings.manage"],"resource":{},
			"condition":{"time_between":["context.time","%s","%s","UTC"]}}`, now.Add(from).Format("15:04"), now.Add(to).Format("15:04"))
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			t.Fatal(err)
		}
		if err := a.state.SavePolicy(p, "root"); err != nil {
			t.Fatal(err)
		}
	}
	policy(2*time.Hour, 3*time.Hour)
	if !a.canDo(asUser(t, a, "root"), "settings.manage") {
		t.Error("denied outside the window")
	}
	policy(-time.Hour, time.Hour)
	if a.canDo(asUser(t, a, "root"), "settings.manage") {
		t.Error("allowed inside the window")
	}
}

func TestTimedPolicyOnClientUse(t *testing.T) {
	a := newTestAdmin(t)
	addTestUser(t, a, "bob", "member")
	addTestUser(t, a, "eve", "member")
	now := time.Now().UTC()
	var p authz.Policy
	json.Unmarshal([]byte(fmt.Sprintf(`{"id":"night","name":"night","effect":"deny","enabled":true,"actions":["client.use"],"resource":{"type":"client"},
		"condition":{"time_between":["context.time","%s","%s","UTC"]}}`, now.Add(2*time.Hour).Format("15:04"), now.Add(3*time.Hour).Format("15:04"))), &p)
	if err := a.state.SavePolicy(p, "x"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.AddClientToken(ClientToken{Name: "gpu", Owner: "bob", TokenHash: "h", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if !a.state.PairClient("eve", "bob", "h").Allowed {
		t.Error("a rule for another time of day blocks dispatch now")
	}
}

func TestOnlyOwnerLiftsDenyOnAccessManagement(t *testing.T) {
	a := newTestAdmin(t)
	withRole(t, a, "own", authz.RoleOwner)
	withRole(t, a, "adm", authz.RoleAdmin)
	deny := authz.Policy{ID: "no-user-admin", Name: "x", Effect: authz.Deny, Enabled: true,
		Subject: authz.SubjectMatcher{IDs: []string{"user:adm"}}, Actions: []string{"user.manage"}}
	if err := a.state.SavePolicy(deny, "own"); err != nil {
		t.Fatal(err)
	}
	other := deny
	other.ID, other.Actions = "plain", []string{"model.use"}
	if err := a.state.SavePolicy(other, "own"); err != nil {
		t.Fatal(err)
	}
	id := url.Values{"id": {deny.ID}}
	off := deny
	off.Enabled = false
	offJSON, _ := json.Marshal(off)
	attempts := map[string]func(user string){
		"delete": func(u string) { postAs(t, a, u, "/", id, a.handleModelRuleDelete) },
		"toggle": func(u string) { postAs(t, a, u, "/", id, a.handleModelRuleToggle) },
		"overwrite as a model rule": func(u string) {
			postAs(t, a, u, "/", url.Values{"id": {deny.ID}, "models": {"m"}, "effect": {"allow"}}, a.handleModelRuleSave)
		},
		"overwrite disabled": func(u string) {
			postAs(t, a, u, "/", url.Values{"policy": {string(offJSON)}}, a.handlePolicySave)
		},
	}
	for name, try := range attempts {
		try("adm")
		if a.canDo(asUser(t, a, "adm"), "user.manage") {
			t.Errorf("%s: an admin lifted an owner's restriction on them", name)
			a.state.SavePolicy(deny, "own")
		}
	}
	// Policies that do not guard access management are still theirs to edit.
	postAs(t, a, "adm", "/", url.Values{"id": {"plain"}}, a.handleModelRuleDelete)
	attempts["delete"]("own")
	ps, _ := a.state.Policies()
	for _, p := range ps {
		if p.ID == "plain" || p.ID == deny.ID {
			t.Errorf("policy %s was not deleted", p.ID)
		}
	}
}

func TestDashboardListsOnlyVisibleClients(t *testing.T) {
	a := newTestAdmin(t)
	a.reqCount = func() int64 { return 0 }
	withRole(t, a, "root", authz.RoleAdmin)
	withRole(t, a, "bob", authz.RoleMember)
	for _, o := range []string{"root", "bob"} {
		a.state.AddClientToken(ClientToken{Name: "box", Owner: o, TokenHash: "h-" + o, CreatedAt: time.Now()})
	}
	get := func(user string) string {
		rr := httptest.NewRecorder()
		a.handleDashboardJSON(rr, asUser(t, a, user))
		return rr.Body.String()
	}
	if body := get("bob"); strings.Contains(body, "root/box") || !strings.Contains(body, "bob/box") || strings.Contains(body, "stats_by_user") {
		t.Errorf("a member's dashboard: %s", body)
	}
	if body := get("root"); !strings.Contains(body, "root/box") || !strings.Contains(body, "bob/box") {
		t.Errorf("an admin's dashboard: %s", body)
	}
}

func TestPasswordSignInsAreAudited(t *testing.T) {
	a := newTestAdmin(t)
	addTestUser(t, a, "bob", "member")
	postLogin(a, "bob", "wrong", "192.0.2.1")
	postLogin(a, "hunter2", "bob", "192.0.2.1")
	postLogin(a, "bob", "pw-bob", "192.0.2.1")
	got := auditActions(t, a)
	want := "auth.login.password.failed:bob | auth.login.password.failed:unknown user | auth.login.password:"
	if got != want {
		t.Errorf("audit log\n got %s\nwant %s", got, want)
	}
}

func TestCredentialChangesAreAudited(t *testing.T) {
	a := newTestAdmin(t)
	withRole(t, a, "root", authz.RoleAdmin)
	a.state.AddAPIKey(APIKey{KeyHash: "k", Label: "ci", Owner: "bob", Priority: "normal", CreatedAt: time.Now()})
	a.state.AddClientToken(ClientToken{Name: "box", Owner: "root", TokenHash: "h", CreatedAt: time.Now()})
	postAs(t, a, "root", "/", url.Values{"key_hash": {"k"}, "priority": {"high"}}, a.handleAPIKeyPriority)
	postAs(t, a, "root", "/", url.Values{"key_hash": {"k"}, "max_concurrent": {"3"}}, a.handleAPIKeyMaxConcurrent)
	postAs(t, a, "root", "/", url.Values{"token_hash": {"h"}, "model": {"m"}, "slots": {"2"}}, a.handleClientTokenOwnerSlots)
	want := "api_key.priority:bob/ci=high | api_key.max_concurrent:bob/ci=3 | client_token.reserved_slots:root/box m=2"
	if got := auditActions(t, a); got != want {
		t.Errorf("audit log\n got %s\nwant %s", got, want)
	}
}

func TestSignInRateLimits(t *testing.T) {
	a := newTestAdmin(t)
	a.rateLimiter = newRateLimiter(time.Minute, 5*time.Minute)
	a.registerRoutes()
	addTestUser(t, a, "root", "admin")
	do := func(method, path, addr string) int {
		r := httptest.NewRequest(method, path, strings.NewReader("username=x&password=y"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = addr
		rr := httptest.NewRecorder()
		a.ServeHTTP(rr, r)
		return rr.Code
	}
	for i := 0; i < 20; i++ {
		if c := do("GET", "/portal/login", "192.0.2.1:1"); c != 200 {
			t.Fatalf("opening the sign-in page %d times: %d", i+1, c)
		}
	}
	// One IPv6 network is one caller.
	var last int
	for i := 0; i < 6; i++ {
		last = do("POST", "/portal/login", fmt.Sprintf("[2001:db8::%x]:1", i+1))
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("6th attempt from one /64: %d, want 429", last)
	}
	if c := do("POST", "/portal/login", "[2001:db8:0:1::1]:1"); c == http.StatusTooManyRequests {
		t.Error("another /64 was limited too")
	}
	// Two routes with the same limit do not share a budget.
	for i := 0; i < 11; i++ {
		do("GET", "/portal/login/magic/verify", "192.0.2.9:1")
	}
	if c := do("GET", "/portal/settings/email/verify", "192.0.2.9:1"); c == http.StatusTooManyRequests {
		t.Error("one route used up another's budget")
	}
}

func TestAccountSignInLimit(t *testing.T) {
	a := newTestAdmin(t)
	a.rateLimiter = newRateLimiter(time.Minute, 5*time.Minute)
	addTestUser(t, a, "bob", "member")
	a.sessions.createWithMeta("bob", "198.51.100.7", "")
	for _, name := range []string{"bob", "nobody"} {
		for i := 0; i < accountFailBurst; i++ {
			// Counted directly; each real attempt costs a bcrypt comparison.
			a.passwordFailed(name)
		}
		if rr := postLogin(a, name, "pw-bob", "192.0.2.1"); sessionCookieFrom(rr) != nil || !strings.Contains(rr.Body.String(), "Too many failed") {
			t.Errorf("%s: attempts from many addresses were not limited", name)
		}
	}
	if rr := postLogin(a, "bob", "pw-bob", "198.51.100.7"); sessionCookieFrom(rr) == nil {
		t.Error("the owner was locked out from an address where they are signed in")
	}
}

// An account with no password must answer as slowly as a wrong password.
func TestSignInTimingWithoutPassword(t *testing.T) {
	// Dear enough for the hash to stand out from the rest of a sign-in.
	was := dummyHash
	bcryptCost = 10
	dummyHash = newDummyHash()
	defer func() { bcryptCost, dummyHash = bcrypt.MinCost, was }()
	a := newTestAdmin(t)
	if err := a.state.AddUser(User{Username: "sso", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	postLogin(a, "nobody", "x", "192.0.2.1")
	unknown := time.Since(start)
	start = time.Now()
	if rr := postLogin(a, "sso", "x", "192.0.2.1"); sessionCookieFrom(rr) != nil {
		t.Fatal("signed in without a password")
	}
	if got := time.Since(start); got < unknown/4 {
		t.Errorf("answered in %v, against %v for an unknown user", got, unknown)
	}
}

func TestPasswordPolicy(t *testing.T) {
	a := newTestAdmin(t)
	withRole(t, a, "root", authz.RoleAdmin)
	addTestUser(t, a, "bob", "member")
	long := strings.Repeat("a", 73)
	for pw, want := range map[string]string{"": "at least 8", "short": "at least 8", long: "at most 72"} {
		body := postAs(t, a, "bob", "/", url.Values{"current": {"pw-bob"}, "new": {pw}, "confirm": {pw}}, a.handleChangePassword).Body.String()
		if !strings.Contains(body, want) {
			t.Errorf("changing to %d characters: page does not say %q", len(pw), want)
		}
	}
	postAs(t, a, "root", "/", url.Values{"username": {"new"}, "password": {"short"}}, a.handleAddUser)
	if _, ok := a.state.LookupUser("new"); ok {
		t.Error("a user was created with a short password")
	}
	if rr := postLogin(a, "bob", "pw-bob", "192.0.2.1"); sessionCookieFrom(rr) == nil {
		t.Error("an existing short password stopped working")
	}

	fresh := newTestAdmin(t)
	r := httptest.NewRequest("POST", "/portal/setup", strings.NewReader("username=root&password=x&confirm=x"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fresh.handleSetup(httptest.NewRecorder(), r)
	if !fresh.state.NeedsSetup() {
		t.Error("setup accepted a one-character password")
	}
}

func TestStateFileIsPrivate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	mode := func() os.FileMode {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	open := func() {
		s, err := LoadState(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(p + "-wal"); err != nil || fi.Mode().Perm()&0o007 != 0 {
			t.Errorf("write-ahead log: %v %v", fi, err)
		}
		s.db.Close()
	}
	open()
	if mode() != 0o600 {
		t.Errorf("new database has mode %o", mode())
	}
	os.Chmod(p, 0o644)
	open()
	if mode() != 0o640 {
		t.Errorf("existing database has mode %o, want 640", mode())
	}
}

func TestAuditLogRetention(t *testing.T) {
	s := newTestState(t)
	s.RecordAudit("a", "new", "", "")
	s.db.Exec(`INSERT INTO audit_log (at, actor, action, target, ip) VALUES (?, 'a', 'old', '', '')`,
		time.Now().Add(-auditRetention-time.Hour).UTC().Format(time.RFC3339))
	if err := s.PruneAuditBefore(time.Now().Add(-auditRetention)); err != nil {
		t.Fatal(err)
	}
	if log, _ := s.GetAuditLog(10); len(log) != 1 || log[0].Action != "new" {
		t.Errorf("left %+v", log)
	}
}

func TestClientTokenCreationAndDownload(t *testing.T) {
	a := newTestAdmin(t)
	a.registerRoutes()
	withRole(t, a, "root", authz.RoleAdmin)
	withRole(t, a, "bob", authz.RoleMember)
	page := postAs(t, a, "root", "/", url.Values{"name": {"box"}, "for_user": {"bob"}}, a.handleClientTokenCreate).Body.String()
	toks := a.state.ClientTokensFor("bob", false)
	if len(toks) != 1 || toks[0].CreatedBy != "root" {
		t.Fatalf("created_by not recorded: %+v", toks)
	}
	if strings.Contains(page, "?token=") {
		t.Error("the page links to a URL holding the token")
	}
	tok, _ := GenClientTokenValue("bob")
	a.state.AddClientToken(ClientToken{Name: "two", Owner: "bob", TokenHash: HashSecret(tok), CreatedAt: time.Now()})

	r := httptest.NewRequest("GET", "/portal/clients/config?token="+tok, nil)
	r.AddCookie(signIn(a, "bob"))
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, r)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET with the token in the URL: %d, want 405", rr.Code)
	}
	for _, h := range []http.HandlerFunc{a.handleClientTokenConfig, a.handleShimConfig} {
		if rr := postAs(t, a, "bob", "/", url.Values{"token": {tok}}, h); rr.Code != 200 || !strings.Contains(rr.Body.String(), tok) {
			t.Errorf("download: %d %s", rr.Code, rr.Body.String())
		}
		for origin, want := range map[string]string{"http://box:53002": `"ws://`, "https://box": `"wss://`, "null": `"wss://`, "": `"wss://`} {
			r := httptest.NewRequest("POST", "/", strings.NewReader(url.Values{"token": {tok}}.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", origin)
			r.AddCookie(signIn(a, "bob"))
			rr := httptest.NewRecorder()
			a.requireAuth(h)(rr, r)
			if !strings.Contains(rr.Body.String(), "router_url: "+want) {
				t.Errorf("origin %q: want %s in %s", origin, want, rr.Body.String())
			}
		}
	}
}
