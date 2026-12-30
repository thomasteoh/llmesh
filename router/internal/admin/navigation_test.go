package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
	"llmesh/router/internal/queue"
)

// getAs requests a portal page through the router's own routes.
func getAs(t *testing.T, a *Admin, username, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.AddCookie(signIn(a, username))
	r.RemoteAddr = nextAddr()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func pageAs(t *testing.T, a *Admin, username, path string) string {
	t.Helper()
	w := getAs(t, a, username, path)
	if w.Code != http.StatusOK {
		t.Fatalf("%s as %s: %d", path, username, w.Code)
	}
	return w.Body.String()
}

// shows fails unless html has every text wanted and none of the rest.
func shows(t *testing.T, what, html string, want map[string]bool) {
	t.Helper()
	for text, shown := range want {
		if strings.Contains(html, text) != shown {
			t.Errorf("%s: %q shown=%t, want %t", what, text, !shown, shown)
		}
	}
}

func TestNavigation_WhoSeesWhat(t *testing.T) {
	a, _ := dashboardFixture(t)
	addTestUser(t, a, "op", "member")
	must(t, a.state.Bind(RoleBinding{Principal: "user:op", Role: authz.RoleOperator}))
	for user, settings := range map[string]bool{"root": true, "op": true, "alice": false} {
		html := pageAs(t, a, user, "/portal/")
		shows(t, user, html, map[string]bool{
			`href="/portal/aliases" class="navlink"`:   true,
			`class="user-link" href="/portal/account"`: true,
			`href="/portal/settings" class="navlink"`:  settings,
			`id="aliases"`:                               true,
			`id="req-count"`:                             settings, // both come with seeing everyone's usage
			`Client tokens`:                              false,
			`<section id="queue-section">`:               true,
			`id="queue-tbody-card" hidden`:               true,
			`id="queue-tbody-empty">Nothing is waiting.`: true,
		})
	}
	for path, entry := range map[string]string{"/portal/aliases": "aliases", "/portal/aliases?alias=fast": "aliases", "/portal/settings": "settings"} {
		if html := pageAs(t, a, "root", path); !strings.Contains(html, `href="/portal/`+entry+`" class="navlink" aria-current="page"`) || strings.Count(html, `aria-current="page"`) != 1 {
			t.Errorf("%s does not mark %s alone as current", path, entry)
		}
	}
	if html := pageAs(t, a, "alice", "/portal/account"); strings.Count(html, `aria-current="page"`) != 1 {
		t.Error("the account link is not marked current on its page")
	}
}

// The figures agree with the pages they link to, so a member's cover their own
// things and not the router's.
func TestDashboard_CountsWhatTheViewerMaySee(t *testing.T) {
	a, h := dashboardFixture(t)
	a.reqCount = func() int64 { return 7319 }
	addTestUser(t, a, "bob", "member")
	must(t, a.state.AddClientToken(ClientToken{Name: "rack", Owner: "root", TokenHash: "hash-root", CreatedAt: time.Now()}))
	dialClient(t, h, "rack", "root", "hash-root")
	waitFor(t, func() bool { return h.ActiveClientCount() == 2 })
	for i, owner := range []string{"root", "root", "alice"} {
		must(t, a.state.AddAPIKey(APIKey{Label: "k" + string(rune('a'+i)), Owner: owner, KeyHash: "h" + string(rune('a'+i)), Priority: "normal", CreatedAt: time.Now()}))
	}
	for user, want := range map[string]struct {
		clients, keys int
		requests      int64
	}{"root": {2, 3, 7319}, "alice": {1, 1, 0}, "bob": {0, 0, 0}} {
		d := getDashboard(t, a, user)
		if d.ActiveClients != want.clients || d.APIKeyCount != want.keys || d.TotalRequests != want.requests || d.TokenCount != want.clients {
			t.Errorf("%s polled %+v, want %+v", user, d, want)
		}
		html := pageAs(t, a, user, "/portal/")
		if !regexp.MustCompile(`id="active-clients">`+string(rune('0'+want.clients))+`<`).MatchString(html) ||
			!strings.Contains(html, `id="api-key-count">`+string(rune('0'+want.keys))+`<`) || strings.Contains(html, "7319") != (want.requests > 0) {
			t.Errorf("%s: the page's counts are not %+v", user, want)
		}
	}
}

// The page said it was updated while its queue stayed as it was at load.
func TestDashboardPoll_CarriesTheQueue(t *testing.T) {
	a, _ := dashboardFixture(t)
	a.queue = queue.New()
	if d := getDashboard(t, a, "root"); d.QueueCount != 0 || d.QueueRowsHTML == "" || strings.TrimSpace(d.QueueRowsHTML) != "" {
		t.Errorf("an empty queue: %d, %q", d.QueueCount, d.QueueRowsHTML)
	}
	for _, owner := range []string{"alice", "carol"} {
		a.queue.Push(types.InferenceRequest{ID: "req-" + owner, Owner: owner, Model: "llama3", EnqueuedAt: time.Now()})
	}
	d := getDashboard(t, a, "root")
	shows(t, "root", d.QueueRowsHTML, map[string]bool{"req-alice": true, "req-carol": true, "/portal/queue/cancel": true, "data-since": true})
	if d.QueueCount != 2 {
		t.Errorf("root counts %d waiting", d.QueueCount)
	}
	// A member learns nothing of the rest, their number included.
	d = getDashboard(t, a, "alice")
	shows(t, "alice", d.QueueRowsHTML, map[string]bool{">alice<": true, "carol": false, "/portal/queue/cancel": false})
	if d.QueueCount != 1 {
		t.Errorf("alice counts %d waiting", d.QueueCount)
	}
	if html := pageAs(t, a, "alice", "/portal/"); !strings.Contains(html, `id="queue-count">1<`) || strings.Contains(html, "carol") {
		t.Error("the page's queue differs from the poll's")
	}
	// Each region the script fills is on the page.
	js, err := os.ReadFile("static/admin.js")
	must(t, err)
	html := pageAs(t, a, "root", "/portal/") + pageAs(t, a, "root", "/portal/aliases")
	for _, m := range regexp.MustCompile(`swapRegion\('([a-z-]+)', d\.`).FindAllStringSubmatch(string(js), -1) {
		for _, id := range []string{m[1], m[1] + "-card", m[1] + "-empty"} {
			if !strings.Contains(html, `id="`+id+`"`) {
				t.Errorf("no element %s", id)
			}
		}
	}
}

func TestAliases_ListedForAllChangedByFew(t *testing.T) {
	a, _ := dashboardFixture(t)
	controls := map[string]bool{"fast": true, "llama3": true, "1st": true, "reachable": true,
		`action="/portal/model-aliases`: false, "Behaviour": false, `id="add-alias"`: false, "tier 0": false}
	shows(t, "alice", pageAs(t, a, "alice", "/portal/aliases"), controls)
	for text := range controls {
		controls[text] = true
	}
	shows(t, "root", pageAs(t, a, "root", "/portal/aliases"), controls)

	if w := getAs(t, a, "alice", "/portal/aliases?alias=fast"); w.Code != http.StatusForbidden {
		t.Errorf("a member opened an alias: %d", w.Code)
	}
	for path, form := range map[string]url.Values{
		"/portal/model-aliases":           {"alias": {"mine"}, "model": {"llama3"}},
		"/portal/model-aliases/reorder":   {"alias": {"fast"}, "model": {"llama3"}, "dir": {"up"}},
		"/portal/model-aliases/delete":    {"alias": {"fast"}},
		"/portal/model-aliases/behaviour": {"alias": {"fast"}, "instructions": {"x"}},
	} {
		if w := submitAs(t, a, "alice", path, form); w.Code != http.StatusForbidden {
			t.Errorf("%s as a member: %d", path, w.Code)
		}
	}
	if len(a.state.AliasMap()) != 1 {
		t.Error("a member changed the aliases")
	}
	// A member is not told of an alias that leads nowhere for them.
	must(t, a.state.SavePolicy(authz.Policy{ID: "no-llama", Name: "x", Effect: authz.Deny, Enabled: true, Actions: []string{"model.use"},
		Subject: authz.SubjectMatcher{IDs: []string{"user:alice"}}, Resource: authz.ResourceMatcher{Type: "model", IDs: []string{"llama3"}}}, "root"))
	shows(t, "alice, refused the model", pageAs(t, a, "alice", "/portal/aliases"), map[string]bool{"fast": false, "llama3": false, "There is no alias you can use": true})
}

// Changing an alias ends on the page that lists them, and a refusal says why
// there, with the form open.
func TestAliases_ChangesReturnToTheList(t *testing.T) {
	a, _ := dashboardFixture(t)
	for _, c := range []struct {
		path string
		form url.Values
	}{
		{"/portal/model-aliases", url.Values{"alias": {"fast"}, "model": {"qwen"}, "tier": {"3"}}},
		{"/portal/model-aliases/reorder", url.Values{"alias": {"fast"}, "model": {"qwen"}, "dir": {"up"}}},
		{"/portal/model-aliases/delete", url.Values{"alias": {"fast"}, "model": {"qwen"}}},
	} {
		if w := submitAs(t, a, "root", c.path, c.form); w.Code != http.StatusFound || w.Header().Get("Location") != "/portal/aliases" {
			t.Errorf("%s: %d to %q", c.path, w.Code, w.Header().Get("Location"))
		}
	}
	w := submitAs(t, a, "root", "/portal/model-aliases", url.Values{"alias": {"x"}, "model": {"y"}, "tier": {"-1"}})
	shows(t, "a bad tier", w.Body.String(), map[string]bool{`id="add-alias" open`: true, "Not added: tier must be": true, `<h1 class="page-title">Aliases</h1>`: true})
}

func TestAliasOrderInWords(t *testing.T) {
	rows := aliasChainRows(map[string][]types.AliasTarget{"a": {
		{Model: "one", Priority: 0}, {Model: "two", Priority: 0}, {Model: "three", Priority: 5}, {Model: "four", Priority: 9}}}, nil)
	var got []string
	for _, r := range rows[0].Targets {
		got = append(got, r.Order)
	}
	if strings.Join(got, " ") != "1st 1st 2nd 3rd" {
		t.Errorf("order: %v", got)
	}
	for n, want := range map[int]string{4: "4th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 102: "102nd", 111: "111th"} {
		if ordinal(n) != want {
			t.Errorf("%d: %s", n, ordinal(n))
		}
	}
}

func TestSettings_OldAddressesLeadToTheAccountPage(t *testing.T) {
	a, _ := dashboardFixture(t)
	if w := getAs(t, a, "alice", "/portal/settings"); w.Code != http.StatusFound || w.Header().Get("Location") != "/portal/account" {
		t.Errorf("a member at Settings: %d to %q", w.Code, w.Header().Get("Location"))
	}
	settings, account := pageAs(t, a, "root", "/portal/settings"), pageAs(t, a, "root", "/portal/account")
	shows(t, "settings", settings, map[string]bool{`name="current"`: false, "portal-token-new": false,
		`<noscript><p class="hint" id="tab-password"><span id="portal-tokens"></span>`: true})
	js, err := os.ReadFile("static/admin.js")
	must(t, err)
	list := regexp.MustCompile(`var movedPanels = \[(.*)\];`).FindStringSubmatch(string(js))
	if list == nil {
		t.Fatal("the script has no movedPanels")
	}
	for _, id := range regexp.MustCompile(`'([a-z-]+)'`).FindAllStringSubmatch(list[1], -1) {
		if !strings.Contains(account, `id="`+id[1]+`"`) {
			t.Errorf("the account page has no #%s", id[1])
		}
	}
}

func TestAccountActionsReportOnTheAccountPage(t *testing.T) {
	a := budgetPortal(t)
	hash, err := HashPassword("correct-horse-1")
	must(t, err)
	must(t, a.state.UpdateUser("bob", func(u *User) { u.PasswordHash = hash }))
	secret := giveToken(t, a, "bob", "ci", "key.view.own")
	for _, c := range []struct {
		path string
		form url.Values
		says string
	}{
		{"password", url.Values{"current": {"x"}, "new": {"a"}, "confirm": {"b"}}, "New passwords do not match."},
		{"password", url.Values{"current": {"wrong"}, "new": {"another-pass-1"}, "confirm": {"another-pass-1"}}, "Current password is incorrect."},
		{"password", url.Values{"current": {"correct-horse-1"}, "new": {"another-pass-1"}, "confirm": {"another-pass-1"}}, "Password updated."},
		{"sessions/revoke", url.Values{"all_others": {"1"}}, "Your other sessions have been signed out."},
		{"sessions/revoke", url.Values{"session": {"none"}}, "Session signed out."},
		{"email", url.Values{"email": {"nonsense"}}, "is not a valid email address."},
		{"email", url.Values{"email": {"bob@example.com"}}, "Email sign-in is not configured"},
		{"email", url.Values{"email": {""}}, "Email address removed."},
		{"email/resend", url.Values{}, "Set an email address first."},
		{"tokens", url.Values{"name": {""}}, "Token not created"},
		{"tokens", url.Values{"name": {"new"}, "expires_days": {"7"}, "perm": {"key.view.own"}}, `id="new-portal-token-val"`},
		{"tokens/revoke", url.Values{"token_hash": {"none"}}, "You have no such token."},
		{"tokens/revoke", url.Values{"token_hash": {HashSecret(secret)}}, "Token ci revoked."},
		{"github/unlink", url.Values{}, "GitHub account unlinked."},
	} {
		w := submitAs(t, a, "bob", "/portal/settings/"+c.path, c.form)
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d", c.path, w.Code)
		}
		shows(t, c.path, w.Body.String(), map[string]bool{`<h1 class="page-title">Account</h1>`: true, c.says: true})
	}
}

// A provider's callback carries only a session cookie, not a request that
// requireAuth has prepared, and still gets the page with its navigation.
func TestAccount_AfterAProviderCallback(t *testing.T) {
	a := budgetPortal(t)
	for user, settings := range map[string]bool{"root": true, "bob": false} {
		r := httptest.NewRequest(http.MethodGet, oauthCallbackPath(providerGitHub), nil)
		r.AddCookie(signIn(a, user))
		w := httptest.NewRecorder()
		a.oauthFailure(w, r, oauthModeLink, "It did not work.")
		shows(t, user, w.Body.String(), map[string]bool{"It did not work.": true, `<h1 class="page-title">Account</h1>`: true,
			`href="/portal/settings" class="navlink"`: settings, "key.create.own": true})
	}
}

func TestAccount_ListsTeams(t *testing.T) {
	a := budgetPortal(t)
	shows(t, "lead", pageAs(t, a, "lead", "/portal/account"), map[string]bool{`id="my-teams"`: true, "maintainer": true, "You are not in a team": false})
	shows(t, "bob", pageAs(t, a, "bob", "/portal/account"), map[string]bool{`id="my-teams"`: true, "You are not in a team": true})
}

// A button that would be refused is not drawn, and a page's form is offered to
// whoever may use it.
func TestPages_ShowOnlyUsableControls(t *testing.T) {
	a, _ := dashboardFixture(t)
	addTestUser(t, a, "aud", "member")
	must(t, a.state.Unbind(RoleBinding{Principal: "user:aud", Role: authz.RoleMember}))
	must(t, a.state.Bind(RoleBinding{Principal: "user:aud", Role: authz.RoleAuditor}))
	must(t, a.state.AddAPIKey(APIKey{Label: "k", Owner: "alice", KeyHash: "hk", Priority: "normal", CreatedAt: time.Now()}))
	for user, may := range map[string]bool{"root": true, "alice": true, "aud": false} {
		shows(t, user, pageAs(t, a, user, "/portal/api-keys"), map[string]bool{"alice/": true, "/portal/api-keys/revoke": may, `data-opens="create-key"`: may,
			"All keys": user != "alice", "Your keys": user == "alice", `for="key-owner"`: user == "root"})
		shows(t, user, pageAs(t, a, user, "/portal/clients"), map[string]bool{"gpu-box": true, "/portal/clients/revoke": may, `data-opens="add-client"`: may,
			`id="client-filter"`: user != "alice", ">version ": true})
	}
	// Names are offered for adding members, so only to those who may add one.
	if html := pageAs(t, a, "alice", "/portal/teams"); strings.Contains(html, "team-user-list") {
		t.Error("a member was sent the list of users")
	}
	// The form opens again with the reason under it.
	shows(t, "a refused team", submitAs(t, a, "root", "/portal/teams", url.Values{"id": {"Not An Id"}}).Body.String(),
		map[string]bool{`id="create-team" open`: true, `class="form-error"`: true})
}
