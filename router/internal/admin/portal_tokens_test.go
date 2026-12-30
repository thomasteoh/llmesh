package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"llmesh/router/internal/authz"
)

// tokenPortal is budgetPortal's people and keys, plus a client of bob's.
func tokenPortal(t *testing.T) *Admin {
	a := budgetPortal(t)
	must(t, a.state.AddClientToken(ClientToken{Name: "gpu", Owner: "bob", TokenHash: "c-bob", CreatedAt: time.Now()}))
	return a
}

// giveToken stores a token directly, past the checks on the form.
func giveToken(t *testing.T, a *Admin, owner, name string, perms ...string) string {
	t.Helper()
	secret, err := GenPortalTokenValue(owner)
	must(t, err)
	stored, _ := json.Marshal(perms)
	_, err = a.state.db.Exec(`INSERT INTO portal_tokens (token_hash, token_prefix, name, owner, permissions, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, HashSecret(secret), "pt-", name, owner, string(stored),
		time.Now().UTC().Format(time.RFC3339), time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	must(t, err)
	return secret
}

var callers int

// nextAddr gives a request an address, and so a rate limit, of its own.
func nextAddr() string {
	callers++
	return fmt.Sprintf("10.0.%d.%d:1", callers/250, callers%250)
}

// call makes a request with a bearer token and no cookie.
func call(a *Admin, method, path, secret string, form url.Values, adjust ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	r.RemoteAddr = nextAddr()
	for _, f := range adjust {
		f(r)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func lastActor(t *testing.T, a *Admin, action string) string {
	t.Helper()
	log, err := a.state.GetAuditLog(1000)
	must(t, err)
	for _, e := range log {
		if e.Action == action {
			return e.Actor
		}
	}
	return ""
}

func auditCount(t *testing.T, a *Admin) int {
	t.Helper()
	log, err := a.state.GetAuditLog(1000)
	must(t, err)
	return len(log)
}

func everyTokenPermission() []string {
	var out []string
	for _, action := range authz.Actions() {
		if tokenAction(action) {
			if authz.Scoped(action) {
				action += ".any"
			}
			out = append(out, action)
		}
	}
	return out
}

// Every listed endpoint works with a token that has its permission, answers in
// JSON, and leaves an audit entry naming the token; without it, it refuses.
func TestPortalToken_EachEndpoint(t *testing.T) {
	forms := map[string]url.Values{
		"/portal/api-keys":                {"label": {"made"}},
		"/portal/api-keys/revoke":         {"key_hash": {"h-ops"}},
		"/portal/api-keys/budget":         {"key_hash": {"h-bob"}, "day_tokens": {"5"}},
		"/portal/api-keys/priority":       {"key_hash": {"h-bob"}, "priority": {"high"}},
		"/portal/api-keys/max-concurrent": {"key_hash": {"h-bob"}, "max_concurrent": {"2"}},
		"/portal/clients":                 {"name": {"made"}},
		"/portal/clients/revoke":          {"token_hash": {"c-bob"}},
		"/portal/clients/owner-slots":     {"token_hash": {"c-bob"}, "model": {"m"}, "slots": {"1"}},
		"/portal/clients/sharing":         {"token_hash": {"c-bob"}, "mode": {"private"}},
		"/portal/jobs/cancel":             {"request_id": {"none"}},
		"/portal/queue/cancel":            {"request_id": {"none"}},
		"/portal/model-aliases":           {"alias": {"al"}, "model": {"m"}},
		"/portal/model-aliases/reorder":   {"alias": {"al"}, "model": {"m"}, "dir": {"up"}},
		"/portal/model-aliases/behaviour": {"alias": {"al"}, "instructions": {"Be brief."}},
		"/portal/model-aliases/delete":    {"alias": {"al"}, "model": {"m"}},
		"/portal/settings/pricing":        {"model": {"m"}, "input_rate": {"1"}, "output_rate": {"2"}},
		"/portal/settings/pricing/delete": {"model": {"m"}},
		"/portal/budgets/owner":           {"owner": {"bob"}, "month_tokens": {"9"}},
	}
	// These record only what they stopped, and nothing is running.
	silent := map[string]bool{"/portal/jobs/cancel": true, "/portal/queue/cancel": true}
	for _, route := range tokenRoutes {
		t.Run(route.Method+route.Path, func(t *testing.T) {
			a := tokenPortal(t)
			if strings.HasPrefix(route.Path, "/portal/model-aliases/") {
				must(t, a.state.AddAlias("al", "first"))
				must(t, a.state.AddAlias("al", "m"))
			}
			must(t, a.state.SetModelPricing("m", 1, 1, BasisEstimated))
			form, path := url.Values{}, route.Path
			if path == "/portal/api/logs" {
				path += "?category=router"
			}
			if route.Method == "POST" {
				if form = forms[route.Path]; form == nil {
					t.Fatal("no form for this endpoint")
				}
			}
			var others []string
			for _, p := range everyTokenPermission() {
				perm, _ := authz.ParsePermission(p)
				if !strings.Contains(" "+strings.Join(route.Actions, " ")+" ", " "+perm.Action+" ") {
					others = append(others, p)
				}
			}
			before := auditCount(t, a)
			w := call(a, route.Method, path, giveToken(t, a, "root", "wrong", others...), form)
			if w.Code != 403 || !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Body.String(), route.Actions[0]) {
				t.Errorf("without its permission: %d %s", w.Code, w.Body)
			}
			if auditCount(t, a) != before {
				t.Error("a refused call changed something")
			}
			for i, action := range route.Actions {
				if authz.Scoped(action) {
					action += ".any"
				}
				name := fmt.Sprintf("ci-%d", i)
				before := auditCount(t, a)
				w := call(a, route.Method, path, giveToken(t, a, "root", name, action), form)
				if w.Code != 200 || !json.Valid(w.Body.Bytes()) || w.Header().Get("Content-Type") != "application/json" {
					t.Fatalf("with %s: %d %s %s", action, w.Code, w.Header().Get("Content-Type"), w.Body)
				}
				if route.Method == "GET" || silent[route.Path] {
					continue
				}
				log, err := a.state.GetAuditLog(1000)
				must(t, err)
				if len(log) != before+1 || log[0].Actor != "root (token "+name+")" {
					t.Errorf("audit log: %+v", log[:len(log)-before])
				}
			}
		})
	}
}

// Whatever its owner may do, a token reaches no other route.
func TestPortalToken_NothingElse(t *testing.T) {
	src, err := os.ReadFile("handler.go")
	must(t, err)
	a := tokenPortal(t)
	secret := giveToken(t, a, "root", "all", everyTokenPermission()...)
	public := regexp.MustCompile(`^/portal/(static/|login|setup|settings/email/verify|api/token-login)`)
	paths := map[string]bool{"/portal/settings/oidc/link": true, "/portal/settings/github/unlink": true,
		"/portal/settings/auth/oidc": true, "/portal/nonsense": true, "/portal/settings/pricing/": true}
	for _, m := range regexp.MustCompile(`HandleFunc\("(/portal/[^"]*)", `).FindAllStringSubmatch(string(src), -1) {
		if !public.MatchString(m[1]) {
			paths[m[1]] = true
		}
	}
	if len(paths) < 60 {
		t.Fatalf("found only %d routes", len(paths))
	}
	before := auditCount(t, a)
	for path := range paths {
		for _, method := range []string{"GET", "POST", "HEAD", "PUT", "DELETE"} {
			if findTokenRoute(method, path) != nil {
				continue
			}
			w := call(a, method, path, secret, url.Values{"username": {"eve"}, "id": {"x"}, "name": {"n"},
				"password": {"a-long-password"}, "expires_days": {"5"}, "perm": {"usage.view.own"}, "role": {"admin"}})
			if w.Code != 403 {
				t.Errorf("%s %s: %d %s", method, path, w.Code, w.Body)
			}
		}
	}
	if auditCount(t, a) != before {
		t.Error("a refused call changed something")
	}
	for _, action := range []string{"user.manage", "user.view", "role.manage", "policy.manage", "owner.manage", "settings.manage", "team.create", "team.manage"} {
		if tokenAction(action) {
			t.Errorf("a token may have %s", action)
		}
	}
}

func TestPortalToken_CSRF(t *testing.T) {
	a := tokenPortal(t)
	secret := giveToken(t, a, "bob", "ci", "key.create.own")
	session := func(value string) func(*http.Request) {
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: value}) }
	}
	sid := a.sessions.create("bob")
	a.sessions.setCSRF(sid, "good")
	keys := func() int { return len(a.state.APIKeysFor("bob", false)) }
	start := keys()
	for _, c := range []struct {
		name, bearer, cookie, csrf string
		code                       int
		made                       bool
	}{
		{"token alone", secret, "", "", 200, true},
		{"session with its CSRF token", "", sid, "good", 200, true},
		{"session and a real token, no CSRF token", secret, sid, "", 403, false},
		{"session and a bogus token, no CSRF token", "pt-bob-nonsense", sid, "", 403, false},
		{"session and someone else's bearer, no CSRF token", "abc", sid, "", 403, false},
		{"session and a bogus token, wrong CSRF token", "pt-bob-nonsense", sid, "bad", 403, false},
		{"dead session and a real token", secret, "gone", "", 302, false},
		{"bogus token alone", "pt-bob-nonsense", "", "", 401, false},
		{"prefix alone", "pt-", "", "", 401, false},
		{"an API key", "sk-bob-x", "", "", 302, false},
	} {
		before := keys()
		form := url.Values{"label": {strings.ReplaceAll(c.name, " ", "-")}, "_csrf": {c.csrf}}
		var adjust []func(*http.Request)
		if c.cookie != "" {
			adjust = append(adjust, session(c.cookie))
		}
		w := call(a, "POST", "/portal/api-keys", c.bearer, form, adjust...)
		if w.Code != c.code || (keys() > before) != c.made {
			t.Errorf("%s: %d (want %d), made a key: %t", c.name, w.Code, c.code, keys() > before)
		}
	}
	if keys() != start+2 {
		t.Errorf("%d keys made", keys()-start)
	}
}

// Only the Authorization header carries a token.
func TestPortalToken_HeaderOnly(t *testing.T) {
	a := tokenPortal(t)
	secret := giveToken(t, a, "bob", "ci", "key.view.own")
	for name, adjust := range map[string]func(*http.Request){
		"query":     func(r *http.Request) { r.URL.RawQuery = "token=" + secret + "&access_token=" + secret },
		"x-api-key": func(r *http.Request) { r.Header.Set("X-Api-Key", secret) },
		"basic":     func(r *http.Request) { r.SetBasicAuth("bob", secret) },
		"no scheme": func(r *http.Request) { r.Header.Set("Authorization", secret) },
		"cookie":    func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: secret}) },
	} {
		if w := call(a, "GET", "/portal/api-keys", "", nil, adjust); w.Code != 302 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := call(a, "GET", "/portal/api-keys", "", nil, func(r *http.Request) { r.Header.Set("Authorization", "bearer "+secret) }); w.Code != 200 {
		t.Errorf("lower-case scheme: %d", w.Code)
	}
	if a.state.ValidAPIKey(secret) {
		t.Error("a portal token works as an API key")
	}
}

// What a token may do is what it was given and what its owner may do now.
func TestPortalToken_NeverBeyondItsOwner(t *testing.T) {
	a := tokenPortal(t)
	sees := func(secret string) string {
		t.Helper()
		w := call(a, "GET", "/portal/api-keys", secret, nil)
		if w.Code != 200 {
			return fmt.Sprint(w.Code)
		}
		var out struct{ Keys []struct{ Owner string } }
		must(t, json.Unmarshal(w.Body.Bytes(), &out))
		var owners []string
		for _, k := range out.Keys {
			owners = append(owners, k.Owner)
		}
		return strings.Join(owners, " ")
	}
	want := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: sees %q, want %q", what, got, want)
		}
	}
	must(t, a.state.AddAPIKey(APIKey{Label: "k", Owner: "lead", KeyHash: "h-lead", CreatedAt: time.Now()}))
	must(t, a.state.AddAPIKey(APIKey{Label: "k", Owner: "adm", KeyHash: "h-adm", CreatedAt: time.Now()}))

	want("a member's own", sees(giveToken(t, a, "lead", "own", "key.view.own")), "lead")
	want("a member's team", sees(giveToken(t, a, "lead", "team", "key.view.team")), "team:ops")
	want("an any-scope token of a member", sees(giveToken(t, a, "bob", "any", "key.view.any")), "bob")
	adm := giveToken(t, a, "adm", "any", "key.view.any", "key.create.any")
	narrow := giveToken(t, a, "adm", "own", "key.view.own", "key.create.own")
	if n := len(strings.Fields(sees(adm))); n != 4 {
		t.Errorf("an admin's any-scope token sees %d keys, want 4", n)
	}
	want("an admin's own-scope token", sees(narrow), "adm")

	create := func(secret string, form url.Values) int {
		return call(a, "POST", "/portal/api-keys", secret, form).Code
	}
	if c := create(narrow, url.Values{"label": {"x"}, "for_user": {"bob"}}); c != 400 {
		t.Errorf("own-scope token made a key for someone else: %d", c)
	}
	if c := create(adm, url.Values{"label": {"x"}, "priority": {"high"}}); c != 400 {
		t.Errorf("token without key.limits set a priority: %d", c)
	}

	// Rights go with the role, at once, and come back with it.
	binding := RoleBinding{Principal: userPrincipal("adm"), Role: "admin"}
	must(t, a.state.Unbind(binding))
	must(t, a.state.Bind(RoleBinding{Principal: userPrincipal("adm"), Role: "member"}))
	want("a demoted admin's token", sees(adm), "adm")
	must(t, a.state.Bind(binding))

	// A policy against sessions, or against tokens, stops a token.
	for _, kind := range []string{"session", "token"} {
		var p authz.Policy
		must(t, json.Unmarshal([]byte(`{"id":"no","effect":"deny","enabled":true,"actions":["key.view"],
			"condition":{"eq":["context.credential_kind","`+kind+`"]}}`), &p))
		must(t, a.state.SavePolicy(p, "root"))
		want("with "+kind+" denied", sees(adm), "")
		must(t, a.state.DeletePolicy("no"))
	}

	must(t, a.state.UpdateUser("adm", func(u *User) { u.Disabled = true }))
	want("a disabled owner's token", sees(adm), "401")
	must(t, a.state.UpdateUser("adm", func(u *User) { u.Disabled = false }))
	if sees(adm) == "401" {
		t.Error("token still refused after its owner was enabled again")
	}
	must(t, a.state.UpdateUser("adm", func(u *User) { u.Disabled = true }))
	must(t, a.state.DeleteUser("root", "adm"))
	must(t, a.state.AddUser(User{Username: "adm", Role: "admin"}))
	want("a token of a deleted user's name", sees(adm), "401")
}

// budget.manage on a token does not reach accounts above a member's.
func TestPortalToken_OwnerBudgets(t *testing.T) {
	a := tokenPortal(t)
	secret := giveToken(t, a, "root", "b", "budget.manage")
	for owner, code := range map[string]int{"bob": 200, "team:ops": 200, "root": 400, "adm": 400, "nobody": 400} {
		if w := call(a, "POST", "/portal/budgets/owner", secret, url.Values{"owner": {owner}, "day_tokens": {"5"}}); w.Code != code {
			t.Errorf("%s: %d %s, want %d", owner, w.Code, w.Body, code)
		}
	}
}

func TestPortalToken_UnreadableOrExpired(t *testing.T) {
	a := tokenPortal(t)
	for name, set := range map[string]string{
		"not json":            `permissions = '{'`,
		"empty":               `permissions = ''`,
		"none":                `permissions = '[]'`,
		"null":                `permissions = 'null'`,
		"unknown permission":  `permissions = '["key.view.own","key.view.everywhere"]'`,
		"forbidden":           `permissions = '["key.view.own","user.manage"]'`,
		"no scope":            `permissions = '["key.view"]'`,
		"wildcard":            `permissions = '["*"]'`,
		"expired":             `expires_at = '2020-01-01T00:00:00Z'`,
		"no expiry":           `expires_at = ''`,
		"nonsensical expiry":  `expires_at = 'never'`,
		"expires this moment": `expires_at = '` + time.Now().UTC().Format(time.RFC3339) + `'`,
	} {
		secret := giveToken(t, a, "bob", name, "key.view.own")
		if w := call(a, "GET", "/portal/api-keys", secret, nil); w.Code != 200 {
			t.Fatalf("before: %d", w.Code)
		}
		_, err := a.state.db.Exec(`UPDATE portal_tokens SET `+set+` WHERE token_hash = ?`, HashSecret(secret))
		must(t, err)
		if w := call(a, "GET", "/portal/api-keys", secret, nil); w.Code != 401 || strings.Contains(w.Body.String(), "bob") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// They are still listed, so they can be revoked.
	page := submitAs(t, a, "bob", "/portal/settings/tokens/revoke", url.Values{"token_hash": {"none"}}).Body.String()
	if n := strings.Count(page, "does not work"); n < 8 {
		t.Errorf("%d unreadable tokens listed", n)
	}
}

func TestPortalToken_Create(t *testing.T) {
	a := tokenPortal(t)
	secretIn := regexp.MustCompile(`id="new-portal-token-val">([^<]+)<`)
	create := func(who string, form url.Values) (secret, page string) {
		w := submitAs(t, a, who, "/portal/settings/tokens", form)
		if m := secretIn.FindStringSubmatch(w.Body.String()); m != nil {
			secret = m[1]
		}
		return secret, w.Body.String()
	}
	good := func(change url.Values) url.Values {
		f := url.Values{"name": {"ci"}, "expires_days": {"30"}, "perm": {"key.view.own"}}
		for k, v := range change {
			f[k] = v
		}
		return f
	}
	for name, change := range map[string]url.Values{
		"no name":           {"name": {""}},
		"name with markup":  {"name": {"a)\nroot (token x"}},
		"no expiry":         {"expires_days": nil},
		"expiry 0":          {"expires_days": {"0"}},
		"negative expiry":   {"expires_days": {"-1"}},
		"expiry too long":   {"expires_days": {"366"}},
		"no permission":     {"perm": nil},
		"unknown":           {"perm": {"key.view.own", "nonsense"}},
		"forbidden":         {"perm": {"user.manage"}},
		"sign-in":           {"perm": {"settings.manage"}},
		"not held":          {"perm": {"audit.view"}},
		"wider than held":   {"perm": {"key.view.any"}},
		"team, in no team":  {"perm": {"key.view.team"}},
		"policy permission": {"perm": {"policy.manage"}},
	} {
		if secret, page := create("bob", good(change)); secret != "" || !strings.Contains(page, "Token not created") {
			t.Errorf("%s: accepted", name)
		}
	}
	if secret, _ := create("root", good(url.Values{"perm": {"user.manage"}})); secret != "" {
		t.Error("an owner made a token with user.manage")
	}

	secret, _ := create("bob", good(nil))
	if !strings.HasPrefix(secret, "pt-bob-") {
		t.Fatalf("secret %q", secret)
	}
	if again, page := create("bob", good(nil)); again != "" || !strings.Contains(page, "already have a token") {
		t.Error("a second token of the same name")
	}
	if s, _ := create("lead", good(url.Values{"perm": {"key.view.team"}})); s == "" {
		t.Error("a team member could not make a team-scoped token")
	}
	list := func() []PortalToken {
		out, err := a.state.PortalTokens("bob")
		must(t, err)
		return out
	}
	tok := list()[0]
	if tok.TokenHash != HashSecret(secret) || strings.Contains(fmt.Sprint(tok), secret) || !tok.LastUsedAt.IsZero() {
		t.Errorf("stored as %+v", tok)
	}
	if life := tok.ExpiresAt.Sub(tok.CreatedAt); life != 30*24*time.Hour {
		t.Errorf("lives %v", life)
	}
	if w := call(a, "GET", "/portal/api-keys", secret, nil); w.Code != 200 {
		t.Fatalf("new token refused: %d", w.Code)
	}
	if list()[0].LastUsedAt.IsZero() {
		t.Error("last use not recorded")
	}
	if got := lastActor(t, a, "portal_token.create"); got != "lead" && got != "bob" {
		t.Errorf("creation recorded by %q", got)
	}

	// Another user cannot revoke it; its owner can.
	submitAs(t, a, "root", "/portal/settings/tokens/revoke", url.Values{"token_hash": {tok.TokenHash}})
	if len(list()) != 1 {
		t.Fatal("someone else revoked it")
	}
	page := submitAs(t, a, "bob", "/portal/settings/tokens/revoke", url.Values{"token_hash": {tok.TokenHash}}).Body.String()
	if len(list()) != 0 || strings.Contains(page, secret) {
		t.Error("not revoked, or its secret shown again")
	}
	if w := call(a, "GET", "/portal/api-keys", secret, nil); w.Code != 401 {
		t.Errorf("revoked token: %d", w.Code)
	}
	if got := lastActor(t, a, "portal_token.revoke"); got != "bob" {
		t.Errorf("revocation recorded by %q", got)
	}
}

// Only what the user holds is offered, narrowest first, and none of it ticked.
func TestPortalToken_Choices(t *testing.T) {
	a := tokenPortal(t)
	page := submitAs(t, a, "bob", "/portal/settings/tokens", url.Values{}).Body.String()
	form := page[strings.Index(page, `action="/portal/settings/tokens#portal-tokens"`):]
	form = form[:strings.Index(form, "</form>")]
	for text, shown := range map[string]bool{"key.create.own": true, "usage.view.own": true, "key.view.team": false,
		"key.view.any": false, "audit.view": false, "user.manage": false, "checked": false} {
		if strings.Contains(form, text) != shown {
			t.Errorf("%s shown=%t, want %t", text, !shown, shown)
		}
	}
}

// The documentation site's portal API page lists the endpoints a token may
// call. It is written by hand, so it is checked against the routes.
func TestPortalToken_DocsListEveryEndpoint(t *testing.T) {
	const docs = "../../../docs/site"
	if _, err := os.Stat(docs); os.IsNotExist(err) {
		t.Skip("the documentation site is not in this checkout")
	}
	page, err := os.ReadFile(docs + "/reference/portal-api.md")
	must(t, err)
	for _, r := range tokenRoutes {
		if row := fmt.Sprintf("| `%s %s` | `%s` |", r.Method, r.Path, strings.Join(r.Actions, "` or `")); !strings.Contains(string(page), row) {
			t.Errorf("docs/site/reference/portal-api.md lacks %s", row)
		}
	}
}
