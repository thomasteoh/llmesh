package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"llmesh/router/internal/authz"
)

// tokenLogin posts a provider access token the fake provider accepts.
func tokenLogin(a *Admin) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/portal/api/token-login", nil)
	req.Header.Set("Authorization", "Bearer at_test")
	rec := httptest.NewRecorder()
	a.handleTokenLogin(rec, req)
	return rec
}

// machineAdmin is oidcPolicyAdmin with the endpoints stored as well, as
// discovery leaves them on a configured router.
func machineAdmin(t *testing.T, doc map[string]any, policy OIDCConfig) (*Admin, *fakeProvider) {
	t.Helper()
	a, f := oidcPolicyAdmin(t, doc, OIDCConfig{})
	policy.Issuer = testOIDCIssuer
	policy.AuthorizeURL, policy.TokenURL, policy.UserInfoURL = f.srv.URL+"/authorize", f.srv.URL+"/token", f.srv.URL+"/userinfo"
	if err := a.state.SetOIDC(policy); err != nil {
		t.Fatal(err)
	}
	return a, f
}

func machinePolicy(role string, subs ...string) OIDCConfig {
	return OIDCConfig{MachineSubjects: pinSubjects(testOIDCIssuer, subs), MachineRole: role}
}

func TestTokenLoginRefusesUnlistedSubject(t *testing.T) {
	for name, policy := range map[string]OIDCConfig{
		"empty allowlist":                {},
		"another subject":                machinePolicy(authz.RoleAdmin, "machine-2"),
		"same subject at another issuer": {MachineSubjects: []string{"https://other.test#machine-1"}, MachineRole: authz.RoleAdmin},
		"mapped role but not listed":     zitadelPolicy,
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := machineAdmin(t, zitadelDoc("machine-1", "bot", "llmesh-admin"), policy)
			rec := tokenLogin(a)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want a refusal; body=%s", rec.Code, rec.Body)
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Error("a session was started")
			}
			if n := len(a.state.Users()); n != 0 {
				t.Errorf("%d accounts were created", n)
			}
		})
	}
}

func TestTokenLoginRequiresOIDCEnabled(t *testing.T) {
	a, _ := machineAdmin(t, zitadelDoc("machine-1", "bot"), machinePolicy(authz.RoleAdmin, "machine-1"))
	if err := a.state.SetOAuth(providerOIDC, "OIDC", OAuthConfig{Enabled: false, ClientID: "cid"}); err != nil {
		t.Fatal(err)
	}
	if rec := tokenLogin(a); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 with OIDC sign-in off", rec.Code)
	}
}

func TestTokenLoginRoles(t *testing.T) {
	both := zitadelSyncPolicy()
	both.TeamMap, both.GroupsClaim = nil, ""
	both.MachineSubjects = pinSubjects(testOIDCIssuer, []string{"machine-1"})
	both.MachineRole = authz.RoleAuditor
	claimOnly := both
	claimOnly.MachineRole = ""

	for _, tc := range []struct {
		name   string
		doc    map[string]any
		policy OIDCConfig
		want   string // "" = refused
	}{
		{"configured role", zitadelDoc("machine-1", "bot"), machinePolicy(authz.RoleOperator, "machine-1"), authz.RoleOperator},
		{"claim wins over configured role", zitadelDoc("machine-1", "bot", "llmesh-ops"), both, authz.RoleOperator},
		{"configured role when claim grants none", zitadelDoc("machine-1", "bot"), both, authz.RoleAuditor},
		{"no role at all", zitadelDoc("machine-1", "bot"), claimOnly, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := machineAdmin(t, tc.doc, tc.policy)
			addTestUser(t, a, "root", "admin")
			rec := tokenLogin(a)
			if tc.want == "" {
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403", rec.Code)
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rec.Code, rec.Body)
			}
			var body struct {
				Username  string `json:"username"`
				CSRFToken string `json:"csrf_token"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Username != "bot" || body.CSRFToken == "" || sessionCookieFrom(rec) == nil {
				t.Fatalf("unusable session: %+v", body)
			}
			if got := a.globalRoles("bot"); !sameRoles(got, tc.want) {
				t.Errorf("roles = %v, want %s", got, tc.want)
			}
			if _, ok := a.state.LookupUserByOAuth(providerOIDC, oidcSubjectID(testOIDCIssuer, "machine-1")); !ok {
				t.Error("account is not stored under its issuer-scoped subject")
			}
			if rec := tokenLogin(a); rec.Code != http.StatusOK || len(a.state.Users()) != 2 {
				t.Errorf("second sign-in: %d, %d users", rec.Code, len(a.state.Users()))
			}
		})
	}
}

func TestTokenLoginHonoursDisabledAccount(t *testing.T) {
	a, _ := machineAdmin(t, zitadelDoc("machine-1", "bot"), machinePolicy(authz.RoleOperator, "machine-1"))
	if rec := tokenLogin(a); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := a.state.UpdateUser("bot", func(u *User) { u.Disabled = true }); err != nil {
		t.Fatal(err)
	}
	if rec := tokenLogin(a); rec.Code != http.StatusForbidden || sessionCookieFrom(rec) != nil {
		t.Fatalf("disabled account: status = %d, want 403 and no session", rec.Code)
	}
}

// Accounts made by the first version of this endpoint hold the bare subject
// and the admin role.
func TestTokenLoginUnscopedAccount(t *testing.T) {
	setup := func(t *testing.T, policy OIDCConfig) *Admin {
		a, _ := machineAdmin(t, zitadelDoc("machine-1", "bot"), policy)
		addTestUser(t, a, "root", "admin")
		if _, err := a.state.ProvisionOIDCUser("bot", "admin", oauthIdentity{ID: "machine-1", Label: "bot"}); err != nil {
			t.Fatal(err)
		}
		if got := a.state.unscopedOIDCAccounts(); len(got) != 1 || got[0] != "bot" {
			t.Fatalf("not flagged for review: %v", got)
		}
		return a
	}
	t.Run("not allowlisted", func(t *testing.T) {
		a := setup(t, machinePolicy(authz.RoleOperator, "machine-2"))
		if rec := tokenLogin(a); rec.Code != http.StatusForbidden || sessionCookieFrom(rec) != nil {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if len(a.state.unscopedOIDCAccounts()) != 1 {
			t.Error("a refused sign-in cleared the review flag")
		}
	})
	t.Run("allowlisted keeps its account at the configured role", func(t *testing.T) {
		a := setup(t, machinePolicy(authz.RoleOperator, "machine-1"))
		if rec := tokenLogin(a); rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body)
		}
		if got := a.globalRoles("bot"); !sameRoles(got, authz.RoleOperator) {
			t.Errorf("roles = %v, want operator only", got)
		}
		if n := len(a.state.Users()); n != 2 {
			t.Errorf("%d users, want the existing account reused", n)
		}
		if got := a.state.unscopedOIDCAccounts(); len(got) != 0 {
			t.Errorf("still flagged: %v", got)
		}
	})
	t.Run("disabled stays refused", func(t *testing.T) {
		a := setup(t, machinePolicy(authz.RoleOperator, "machine-1"))
		if err := a.state.UpdateUser("bot", func(u *User) { u.Disabled = true }); err != nil {
			t.Fatal(err)
		}
		if rec := tokenLogin(a); rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})
}

func TestMachineAccountSettingsForm(t *testing.T) {
	a, f := machineAdmin(t, zitadelDoc("machine-1", "bot"), OIDCConfig{})
	addTestUser(t, a, "adm", "admin")
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 "http://" + r.Host,
			"authorization_endpoint": f.srv.URL + "/authorize",
			"token_endpoint":         f.srv.URL + "/token",
			"userinfo_endpoint":      f.srv.URL + "/userinfo",
		})
	}))
	defer issuer.Close()
	save := func(role, subs string) string {
		form := url.Values{"enabled": {"on"}, "client_id": {"cid"}, "issuer": {issuer.URL},
			"machine_subjects": {subs}, "machine_role": {role}}
		return postAs(t, a, "adm", "/portal/settings/auth/oidc", form, a.handleOAuthSettingsUpdate(providerOIDC)).Body.String()
	}

	for role, want := range map[string]string{
		"":                   "choose a role for machine accounts",
		"nosuch":             "unknown role",
		authz.RoleOwner:      "permissions you do not hold",
		authz.RoleTeamMember: "machine accounts",
	} {
		if body := save(role, "machine-1"); !strings.Contains(body, want) {
			t.Errorf("role %q: page does not say %q", role, want)
		}
		if n := len(a.state.OIDC().MachineSubjects); n != 0 {
			t.Fatalf("role %q was saved", role)
		}
	}

	page := save(authz.RoleOperator, "machine-1\r\n"+issuer.URL+"#machine-3\r\nmachine-1\r\n")
	got := a.state.OIDC()
	want := issuer.URL + "#machine-1 " + issuer.URL + "#machine-3"
	if strings.Join(got.MachineSubjects, " ") != want || got.MachineRole != authz.RoleOperator {
		t.Fatalf("stored %v role %q", got.MachineSubjects, got.MachineRole)
	}
	if !strings.Contains(page, issuer.URL+"#machine-3") {
		t.Error("the saved subjects are not shown on the page")
	}
	if rec := tokenLogin(a); rec.Code != http.StatusOK {
		t.Errorf("sign-in after saving: %d %s", rec.Code, rec.Body)
	}
}

func TestTokenLoginRejectsBadRequests(t *testing.T) {
	a, _ := machineAdmin(t, zitadelDoc("machine-1", "bot"), machinePolicy(authz.RoleOperator, "machine-1"))
	for _, tc := range []struct {
		method, auth string
		want         int
	}{
		{"POST", "", http.StatusUnauthorized},
		{"POST", "Bearer", http.StatusUnauthorized},
		{"POST", "Bearer not-a-token", http.StatusUnauthorized},
		{"GET", "Bearer at_test", http.StatusMethodNotAllowed},
	} {
		req := httptest.NewRequest(tc.method, "/portal/api/token-login", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		a.handleTokenLogin(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %q: status = %d, want %d", tc.method, tc.auth, rec.Code, tc.want)
		}
	}
}
