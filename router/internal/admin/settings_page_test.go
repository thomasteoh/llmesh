package admin

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
)

func settingsAs(t *testing.T, a *Admin, who string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/portal/settings", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.sessions.create(who)})
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s got %d", who, w.Code)
	}
	return w.Body.String()
}

var (
	fieldTag = regexp.MustCompile(`(?s)<input\b[^>]*>|<textarea\b[^>]*>.*?</textarea>|<select\b`)
	attrPair = regexp.MustCompile(`([a-z-]+)="([^"]*)"`)
	idAttr   = regexp.MustCompile(` id="([^"]*)"`)
)

// sentBy is what a browser sends for the form that posts to action, as the page
// renders it: fields that are disabled and boxes that are clear are left out.
func sentBy(t *testing.T, page, action string) url.Values {
	t.Helper()
	at := strings.Index(page, `action="`+action+`"`)
	if at < 0 || strings.Count(page, `action="`+action+`"`) != 1 {
		t.Fatalf("want one form that posts to %s", action)
	}
	form := page[at:]
	form = form[:strings.Index(form, "</form>")]
	out := url.Values{}
	for _, f := range fieldTag.FindAllString(form, -1) {
		tag := f[:strings.Index(f+">", ">")]
		attr := map[string]string{}
		for _, m := range attrPair.FindAllStringSubmatch(tag, -1) {
			attr[m[1]] = html.UnescapeString(m[2])
		}
		bare := " " + attrPair.ReplaceAllString(tag, "") + " "
		switch {
		case strings.HasPrefix(tag, "<select"):
			t.Fatal("sentBy does not read selects")
		case attr["name"] == "" || strings.Contains(bare, " disabled "):
		case attr["type"] == "checkbox":
			if strings.Contains(bare, " checked ") {
				out.Add(attr["name"], "on")
			}
		case strings.HasPrefix(tag, "<textarea"):
			body := strings.TrimSuffix(f[len(tag)+1:], "</textarea>")
			out.Add(attr["name"], html.UnescapeString(strings.TrimPrefix(body, "\n")))
		default:
			out.Add(attr["name"], attr["value"])
		}
	}
	return out
}

// The server reads a box that was not sent as off, so whatever the page hides or
// moves, saving it untouched must change nothing.
func TestOptimizationForm_SavesEverySetting(t *testing.T) {
	a := budgetPortal(t)
	const action = "/portal/settings/optimization#tab-optimization"
	save := func(name string) url.Values {
		t.Helper()
		want := a.state.RequestOpts()
		form := sentBy(t, settingsAs(t, a, "root"), action)
		if w := submitAs(t, a, "root", "/portal/settings/optimization", form); w.Code >= 400 {
			t.Fatalf("%s: status %d", name, w.Code)
		}
		if got := a.state.RequestOpts(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: saving the page changed the settings\n got %+v\nwant %+v", name, got, want)
		}
		return form
	}

	form := save("defaults")
	for key := range optNumbers {
		if !form.Has(key) {
			t.Errorf("the form does not send %s", key)
		}
	}
	if !form.Has("drop_system_lines") {
		t.Error("the form does not send drop_system_lines")
	}

	// Every number away from its default, so that one going back would show.
	numbers := map[string]string{}
	for key, n := range optNumbers {
		d := types.DefaultOptimizationTuning()
		numbers[key] = fmtInt(*n.field(&d) + 1)
	}
	must(t, a.state.SetRequestOptNumbers(numbers))
	must(t, a.state.SetDropSystemLines("x-id:\n<date> & \"time\""))
	for _, on := range []bool{true, false} {
		for _, key := range optFormKeys {
			must(t, a.state.SetRequestOpt(key, on))
		}
		form = save("all on or off")
		for _, key := range optFormKeys {
			if form.Has(key) != on {
				t.Errorf("%s: sent=%t with every option on=%t", key, form.Has(key), on)
			}
		}
	}

	// Each option alone: turning a parent off keeps what is under it.
	for _, key := range optFormKeys {
		must(t, a.state.SetRequestOpt(key, true))
		save(key + " alone")
		must(t, a.state.SetRequestOpt(key, false))
	}
	if len(optFormKeys) != len(optKeys) {
		t.Errorf("the handler reads %d options of %d", len(optFormKeys), len(optKeys))
	}
	if page := settingsAs(t, a, "root"); !strings.Contains(page, "default 2000") {
		t.Error("the page does not show the defaults")
	}
}

func fmtInt(n int) string { return formatTokens(ptr(int64(n))) }

var settingsPanels = map[string]string{
	"tab-users": "user.view", "tab-roles": "user.view", "tab-models": "policy.view", "tab-policies": "policy.view",
	"tab-general": "settings.manage", "tab-signin": "settings.manage", "tab-optimization": "settings.manage", "tab-webhooks": "settings.manage",
	"tab-pricing": "pricing.manage", "tab-logs": "settings.view",
}

func TestSettingsPanels_OnlyForThoseWhoMayUseThem(t *testing.T) {
	a := budgetPortal(t)
	must(t, a.state.AddUser(User{Username: "aud", Role: "member"}))
	must(t, a.state.Bind(RoleBinding{Principal: userPrincipal("aud"), Role: authz.RoleAuditor}))
	heading := regexp.MustCompile(`(?s)<div class="section-header">\s*<h2 class="section-title">[^<]+</h2>.*?<p class="section-note">`)
	for _, who := range []string{"root", "adm", "op", "aud", "bob"} {
		if r := asUser(t, a, who); !a.hasSettings(r) {
			rr := httptest.NewRecorder()
			a.handleSettings(rr, r)
			if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/portal/account" {
				t.Errorf("%s has no panel but got %d %s", who, rr.Code, rr.Header().Get("Location"))
			}
			continue
		}
		page := settingsAs(t, a, who)
		ids := map[string]bool{}
		for _, m := range idAttr.FindAllStringSubmatch(page, -1) {
			if ids[m[1]] {
				t.Errorf("%s: two elements have the id %s", who, m[1])
			}
			ids[m[1]] = true
		}
		for panel, perm := range settingsPanels {
			may := a.canDo(asUser(t, a, who), perm)
			link := strings.Contains(page, `href="#`+panel+`" data-tab-target="`+panel+`"`)
			if ids[panel] != may || link != may {
				t.Errorf("%s: panel %s shown=%t, in the menu=%t, want %t", who, panel, ids[panel], link, may)
			}
			if !may {
				continue
			}
			body := page[strings.Index(page, `<div id="`+panel+`"`):]
			if at := heading.FindStringIndex(body); at == nil || at[0] > 200 {
				t.Errorf("%s: %s does not open with a heading and a note", who, panel)
			}
		}
		for _, m := range regexp.MustCompile(` href="#([^"]+)"`).FindAllStringSubmatch(page, -1) {
			if !ids[m[1]] {
				t.Errorf("%s: a link goes to #%s, which is not on the page", who, m[1])
			}
		}
		for _, form := range []struct{ id, perm string }{
			{"user-new", "user.manage"}, {"role-editor", "role.manage"}, {"rule-new", "policy.manage"},
			{"new-policy", "policy.manage"}, {"simulator", "policy.simulate"}, {"webhook-new", "settings.manage"},
			{"signin-oidc", "settings.manage"}, {"signin-smtp", "settings.manage"},
		} {
			if may := a.canDo(asUser(t, a, who), form.perm); ids[form.id] != may {
				t.Errorf("%s: #%s shown=%t, want %t", who, form.id, ids[form.id], may)
			}
		}
	}
}

// A form behind a button opens again when the server refuses what it sent.
func TestSettingsForms_OpenAfterAnError(t *testing.T) {
	a := budgetPortal(t)
	open := func(page, id string) bool {
		return regexp.MustCompile(`<details[^>]* id="` + id + `"[^>]* open`).MatchString(page)
	}
	page := settingsAs(t, a, "root")
	for path, id := range createForms {
		// With no webhook to list, its form is open to begin with.
		if id != "webhook-new" && open(page, id) {
			t.Errorf("#%s starts open", id)
		}
		if refused := submitAs(t, a, "root", path, url.Values{}).Body.String(); !open(refused, id) {
			t.Errorf("#%s is closed after %s refused it", id, path)
		}
	}
}

func TestUsersPanel_RowControls(t *testing.T) {
	a := budgetPortal(t)
	row := func(page, user string) string {
		at := strings.Index(page, `class="cell-name">`+user)
		if at < 0 {
			t.Fatalf("no row for %s", user)
		}
		rest := page[at:]
		rest = rest[:strings.Index(rest, "</tbody>")]
		if end := strings.Index(rest[1:], `class="cell-name">`); end > 0 {
			return rest[:end]
		}
		return rest
	}
	page := settingsAs(t, a, "adm")
	for _, name := range []string{"Disable bob", "Sign out bob", "Reset password for bob"} {
		if !strings.Contains(row(page, "bob"), `aria-label="`+name+`"`) {
			t.Errorf("no button named %q", name)
		}
	}
	if r := row(page, "bob"); !strings.Contains(r, `class="row-detail"`) || !strings.Contains(r, `id="attrs-bob"`) || !strings.Contains(r, `id="budget-owner-bob"`) {
		t.Error("bob's editors are not in a row of their own")
	}
	// An admin cannot change an owner, so is told that in place of controls.
	if r := row(page, "root"); strings.Contains(r, "<form") || !strings.Contains(r, "only an owner can change this account") {
		t.Errorf("an admin gets controls for an owner's account: %s", r)
	}
	if r := row(settingsAs(t, a, "root"), "root"); !strings.Contains(r, "<form") {
		t.Error("an owner gets no controls for an owner's account")
	}
	// Enabling or disabling someone ends on the list, not the first panel.
	for _, action := range []string{"disable", "enable"} {
		w := submitAs(t, a, "root", "/portal/settings/users/"+action, url.Values{"username": {"bob"}})
		if to := w.Header().Get("Location"); to != "/portal/settings#tab-users" {
			t.Errorf("%s goes to %q", action, to)
		}
	}
}

// Every field of the OpenID Connect form is posted by name, so none may be lost
// or renamed when the form is rearranged.
func TestOIDCForm_HasEveryField(t *testing.T) {
	a := budgetPortal(t)
	page := settingsAs(t, a, "root")
	form := page[strings.Index(page, `action="/portal/settings/auth/oidc`):]
	form = form[:strings.Index(form, "</form>")]
	var names []string
	for _, m := range regexp.MustCompile(` name="([^"]+)"`).FindAllStringSubmatch(form, -1) {
		names = append(names, m[1])
	}
	slices.Sort(names)
	want := []string{"_csrf", "attr_map", "auth_method", "client_id", "client_secret", "enabled", "extra_scopes", "groups_claim",
		"issuer", "machine_role", "machine_subjects", "name", "provision", "revalidate_minutes", "role_map", "roles_claim", "team_map"}
	if !slices.Equal(names, want) {
		t.Errorf("fields: %v", names)
	}
}
