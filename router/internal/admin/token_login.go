package admin

import (
	"encoding/json"
	"net/http"
	"strings"
)

// handleTokenLogin signs a machine account in with a provider access token
// instead of the browser authorization-code flow: a Zitadel service user, say,
// posts the token it got from the client_credentials grant and receives a
// portal session.
//
// A userinfo response proves who a token belongs to and nothing more. It does
// not say which application the token was issued to, so any token the provider
// honours, for any user and any application, would pass that check. What
// decides access is therefore the allowlist in the OIDC settings: a subject
// not named there is refused, and an empty list, the default, refuses everyone
// without contacting the provider.
func (a *Admin) handleTokenLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The token is read from the Authorization header, never from a form or
	// query value: a machine credential must not be accepted from a URL.
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || token == "" {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}

	p, _, ready := a.providerReady(providerOIDC)
	cfg := a.state.OIDC()
	if !ready || len(cfg.MachineSubjects) == 0 {
		http.Error(w, "token sign-in is not enabled", http.StatusNotFound)
		return
	}

	ident, err := a.fetchOAuthIdentity(r.Context(), p, token)
	if err != nil {
		a.log.Info("admin: token login rejected", "error", err)
		http.Error(w, "token rejected", http.StatusUnauthorized)
		return
	}

	ip := a.clientIP(r)
	refuse := func(reason, msg string) {
		a.log.Info("admin: token login refused", "subject", ident.ID, "reason", reason)
		// The subject is what an admin adds to the allowlist, so it is
		// recorded in full.
		a.state.RecordAudit("", "auth.login.token.refused", ident.ID+" "+reason, ip)
		http.Error(w, msg, http.StatusForbidden)
	}
	if !cfg.machineAllowed(ident.ID) {
		refuse("not allowlisted", "this account may not sign in with a token")
		return
	}
	roles := a.machineRoles(cfg, ident)
	if len(roles) == 0 {
		refuse("no role", "this account has been granted no role")
		return
	}

	u, ok := a.state.LookupUserByOAuth(providerOIDC, ident.ID)
	if !ok {
		u, ok = a.state.adoptUnscopedOIDCAccount(cfg.Issuer, ident.ID)
	}
	if !ok {
		u, err = a.state.ProvisionOIDCUser(provisionedUsername(ident), legacyRoleOf(roles), ident)
		if err != nil {
			a.log.Error("admin: token login provisioning failed", "label", ident.Label, "error", err)
			http.Error(w, "could not provision account", http.StatusInternalServerError)
			return
		}
		a.state.RecordAudit(u.Username, "user.provision.oidc.token", ident.Label+" roles="+strings.Join(roles, ","), ip)
	}
	if u.Disabled {
		refuse("account disabled", "account disabled")
		return
	}
	// An account made here and linked keeps the role set here, as it does for
	// a browser sign-in.
	if u.ManagedBy == providerOIDC {
		a.syncManagedRoles(u.Username, roles, ip)
	}

	a.state.RecordAudit(u.Username, "auth.login.token", ident.Label, ip)
	_, csrf := a.startSessionWithCSRF(w, r, u.Username, "")

	// The client needs the CSRF token that guards the provisioning endpoints,
	// so it is returned here rather than fetched from a rendered page.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"username":   u.Username,
		"csrf_token": csrf,
		"location":   "/portal/",
	})
}

// machineAllowed reports whether an identity (an oidcSubjectID) may sign in
// with a token.
func (c OIDCConfig) machineAllowed(id string) bool {
	for _, s := range c.MachineSubjects {
		if s == id {
			return true
		}
	}
	return false
}

// machineRoles is what an allowlisted identity holds: the roles the provider
// grants it, or the role the admin chose for machine accounts when it grants
// none. Roles deleted since they were configured are dropped.
func (a *Admin) machineRoles(cfg OIDCConfig, ident oauthIdentity) []string {
	granted, _ := cfg.rolesFor(ident.Claims)
	if len(granted) == 0 && cfg.MachineRole != "" {
		granted = []string{cfg.MachineRole}
	}
	var roles []string
	for _, r := range granted {
		if a.state.roleExists(r) {
			roles = append(roles, r)
		}
	}
	return roles
}

// pinSubjects scopes admin-entered subjects to the issuer. An entry already in
// oidcSubjectID form keeps the issuer it names, so pointing the router at
// another provider leaves the old entries matching nobody there.
func pinSubjects(issuer string, subs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range subs {
		if !strings.Contains(s, "://") {
			s = oidcSubjectID(issuer, s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Accounts created through token sign-in by earlier releases were stored under
// the bare subject, without the issuer, and always as admins.
const unscopedOIDCAccount = `managed_by = 'oidc' AND oidc_subject <> '' AND instr(oidc_subject, '#') = 0`

// unscopedOIDCAccounts lists them, so an admin can review what they left.
func (s *State) unscopedOIDCAccounts() []string {
	rows, err := s.db.Query(`SELECT username FROM users WHERE disabled = 0 AND ` + unscopedOIDCAccount + ` ORDER BY username`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out
}

// adoptUnscopedOIDCAccount moves such an account to its issuer-scoped id once
// that identity has been allowlisted and has signed in, so it keeps its
// account rather than getting a second one.
func (s *State) adoptUnscopedOIDCAccount(issuer, id string) (User, bool) {
	sub, ok := strings.CutPrefix(id, oidcSubjectID(issuer, ""))
	if !ok || sub == "" {
		return User{}, false
	}
	res, err := s.db.Exec(`UPDATE users SET oidc_subject = ? WHERE oidc_subject = ? AND `+unscopedOIDCAccount, id, sub)
	if err != nil {
		return User{}, false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return User{}, false
	}
	return s.LookupUserByOAuth(providerOIDC, id)
}
