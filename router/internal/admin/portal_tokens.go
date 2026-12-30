package admin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"llmesh/router/internal/authz"
)

// Portal tokens let a program call the portal's HTTP API without a session.
//
// A token acts as the user who made it, for a chosen part of what they may do:
// can answers yes only when the token's permissions and the user's rights at
// that moment both cover the action. Tokens work on the routes listed in
// tokenRoutes and nowhere else, so a new route is closed to them until someone
// opens it, and what a token must never touch (tokens, passwords, sign-in,
// roles, policies, users) is simply not listed.

// portalTokenPrefix starts every portal token. An Authorization header with
// anything else is not addressed to the portal: a proxy in front may add its own.
const portalTokenPrefix = "pt-"

// maxPortalTokenDays is the longest a token may live.
const maxPortalTokenDays = 365

// PortalToken is one stored token. The secret itself is not kept.
type PortalToken struct {
	TokenHash   string
	TokenPrefix string
	Name        string
	Owner       string // always a user
	Permissions []authz.Permission
	CreatedAt   time.Time
	ExpiresAt   time.Time
	LastUsedAt  time.Time // zero until first use; updated at most once a minute
	// Unreadable is set when the stored permissions or expiry make no sense.
	// Such a token is listed, so it can be revoked, but does not work.
	Unreadable bool
}

// Expired reports whether the token has run out, for the list.
func (t PortalToken) Expired() bool { return !time.Now().Before(t.ExpiresAt) }

const portalTokenSchema = `
	CREATE TABLE IF NOT EXISTS portal_tokens (
		token_hash   TEXT PRIMARY KEY,
		token_prefix TEXT NOT NULL,
		name         TEXT NOT NULL,
		owner        TEXT NOT NULL,
		permissions  TEXT NOT NULL,
		created_at   TEXT NOT NULL,
		expires_at   TEXT NOT NULL,
		last_used_at TEXT NOT NULL DEFAULT '',
		UNIQUE (owner, name)
	);
	CREATE TRIGGER IF NOT EXISTS portal_tokens_user_gone AFTER DELETE ON users BEGIN
		DELETE FROM portal_tokens WHERE owner = OLD.username;
	END;`

// --- What a token can call ---

// tokenRoute is a portal route that accepts portal tokens.
type tokenRoute struct {
	Method, Path string
	// Actions are the permissions the route is for; a token needs one of them.
	// The handler still decides what each may reach.
	Actions []string
	Fields  string // form fields or query parameters
	Does    string
}

// tokenRoutes is the whole of what portal tokens can do, and the Help page's
// table of it.
var tokenRoutes = []tokenRoute{
	{"GET", "/portal/api/usage", []string{"usage.view"}, "range (24h, 7d, 30d, 90d), group, step, tz", "Token, request and cost figures over time"},
	{"GET", "/portal/api/perf", []string{"usage.view"}, "range (24h, 7d, 30d, 90d), group, metric, step, tz", "Speed and waiting times over time"},
	{"GET", "/portal/api/performance", []string{"usage.view"}, "range (1h, 6h, 24h, 7d, 30d), model, client, split (model, client), step, tz", "Speeds, waits and failures over time, with medians and the slowest 5%"},
	{"GET", "/portal/api/requests", []string{"usage.view"}, "range, from, to, model, client, outcome (failed), sort (recent, ttft, queue, run, generation), limit, format (csv)", "Single requests with their timings"},
	{"GET", "/portal/api/jobs", []string{"job.view", "client.manage"}, "", "Requests running now"},
	{"GET", "/portal/api/connections", []string{"client.view"}, "", "Connected clients"},
	{"GET", "/portal/api/logs", []string{"settings.view"}, "category (router, api, hub, scheduler, admin), limit", "Recent router logs"},
	{"GET", "/portal/api/audit", []string{"audit.view"}, "limit", "The audit log"},
	{"GET", "/portal/api-keys", []string{"key.view"}, "", "List API keys"},
	{"POST", "/portal/api-keys", []string{"key.create"}, "label, for_user, expires_days, priority, scope_models, scope_endpoints", "Create an API key"},
	{"POST", "/portal/api-keys/revoke", []string{"key.manage"}, "key_hash", "Revoke an API key"},
	{"POST", "/portal/api-keys/budget", []string{"key.manage"}, "key_hash, day_tokens, month_tokens, day_cost, month_cost", "Set an API key's budget; a field left out is no limit"},
	{"POST", "/portal/api-keys/priority", []string{"key.limits"}, "key_hash, priority", "Set an API key's priority"},
	{"POST", "/portal/api-keys/max-concurrent", []string{"key.limits"}, "key_hash, max_concurrent", "Set an API key's concurrency limit"},
	{"GET", "/portal/clients", []string{"client.view"}, "", "List clients"},
	{"POST", "/portal/clients", []string{"client.create"}, "name, for_user", "Create a client and its token"},
	{"POST", "/portal/clients/revoke", []string{"client.manage"}, "token_hash", "Revoke a client's token"},
	{"POST", "/portal/clients/owner-slots", []string{"client.share"}, "token_hash, model, slots", "Reserve slots for the client's owner"},
	{"POST", "/portal/clients/sharing", []string{"client.share"}, "token_hash, mode, with, per_requester_max, reserved_default", "Set who may use a client"},
	{"POST", "/portal/jobs/cancel", []string{"job.cancel", "client.manage"}, "request_id", "Stop a running request"},
	{"POST", "/portal/queue/cancel", []string{"queue.cancel"}, "request_id", "Drop a queued request"},
	{"POST", "/portal/model-aliases", []string{"alias.manage"}, "alias, model, tier", "Add a model to an alias"},
	{"POST", "/portal/model-aliases/reorder", []string{"alias.manage"}, "alias, model, dir", "Move a model up or down in an alias"},
	{"POST", "/portal/model-aliases/behaviour", []string{"alias.manage"}, "alias, instructions, temperature, top_p, max_tokens, reasoning_effort, (each)_fixed, defaults, fixed, format (labels, schema), labels, schema, check, retries", "Replace what an alias does to its requests; a field left out is cleared"},
	{"POST", "/portal/model-aliases/delete", []string{"alias.manage"}, "alias, model", "Remove a model from an alias, or the alias"},
	{"POST", "/portal/settings/pricing", []string{"pricing.manage"}, "model, input_rate, output_rate, cached_rate, basis", "Set a model's rates"},
	{"POST", "/portal/settings/pricing/delete", []string{"pricing.manage"}, "model", "Remove a model's rates"},
	{"POST", "/portal/budgets/owner", []string{"budget.manage"}, "owner, day_tokens, month_tokens, day_cost, month_cost", "Set the budget of a user or team"},
}

func findTokenRoute(method, path string) *tokenRoute {
	for i := range tokenRoutes {
		if tokenRoutes[i].Method == method && tokenRoutes[i].Path == path {
			return &tokenRoutes[i]
		}
	}
	return nil
}

// tokenAction reports whether a token may hold permissions for an action: only
// those some route is for.
func tokenAction(action string) bool {
	return slices.ContainsFunc(tokenRoutes, func(r tokenRoute) bool { return slices.Contains(r.Actions, action) })
}

// parseTokenPermissions reads a token's permissions. One that is unknown, or
// that no token may have, spoils the whole list: what was meant is anyone's
// guess, and a guess could grant too much.
func parseTokenPermissions(names []string) ([]authz.Permission, error) {
	if len(names) == 0 {
		return nil, errors.New("a token needs at least one permission")
	}
	out := make([]authz.Permission, 0, len(names))
	for _, n := range names {
		p, err := authz.ParsePermission(n)
		if err != nil {
			return nil, err
		}
		if !tokenAction(p.Action) {
			return nil, fmt.Errorf("a token cannot have the permission %q", n)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// --- Storage ---

const portalTokenColumns = `token_hash, token_prefix, name, owner, permissions, created_at, expires_at, last_used_at`

func scanPortalToken(sc rowScanner) (PortalToken, error) {
	var t PortalToken
	var perms, created, expires, used string
	if err := sc.Scan(&t.TokenHash, &t.TokenPrefix, &t.Name, &t.Owner, &perms, &created, &expires, &used); err != nil {
		return PortalToken{}, err
	}
	var names []string
	err := json.Unmarshal([]byte(perms), &names)
	if err == nil {
		t.Permissions, err = parseTokenPermissions(names)
	}
	var expErr error
	t.ExpiresAt, expErr = time.Parse(time.RFC3339, expires)
	t.Unreadable = err != nil || expErr != nil
	t.CreatedAt, _ = time.Parse(time.RFC3339, created)
	t.LastUsedAt, _ = time.Parse(time.RFC3339, used)
	return t, nil
}

func (s *State) portalToken(hash string) (PortalToken, error) {
	return scanPortalToken(s.db.QueryRow(`SELECT `+portalTokenColumns+` FROM portal_tokens WHERE token_hash = ?`, hash))
}

// PortalTokens lists a user's tokens, newest first.
func (s *State) PortalTokens(owner string) ([]PortalToken, error) {
	rows, err := s.db.Query(`SELECT `+portalTokenColumns+` FROM portal_tokens WHERE owner = ? ORDER BY created_at DESC, name`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PortalToken
	for rows.Next() {
		t, err := scanPortalToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AddPortalToken stores a token.
func (s *State) AddPortalToken(t PortalToken) error {
	names := make([]string, len(t.Permissions))
	for i, p := range t.Permissions {
		names[i] = p.String()
	}
	perms, err := json.Marshal(names)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO portal_tokens (token_hash, token_prefix, name, owner, permissions, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, t.TokenHash, t.TokenPrefix, t.Name, t.Owner, string(perms),
		t.CreatedAt.UTC().Format(time.RFC3339), t.ExpiresAt.UTC().Format(time.RFC3339))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("you already have a token named %q", t.Name)
	}
	return err
}

// RevokePortalToken deletes one of owner's tokens and returns its name, or ""
// if they have no such token.
func (s *State) RevokePortalToken(owner, hash string) (string, error) {
	t, err := s.portalToken(hash)
	if err != nil || t.Owner != owner {
		return "", nil
	}
	_, err = s.db.Exec(`DELETE FROM portal_tokens WHERE token_hash = ? AND owner = ?`, hash, owner)
	return t.Name, err
}

// GenPortalTokenValue makes a new secret.
func GenPortalTokenValue(owner string) (string, error) {
	r, err := genRandom(16)
	if err != nil {
		return "", err
	}
	return portalTokenPrefix + owner + "-" + r, nil
}

// --- Requests ---

const ctxPortalToken contextKey = 3

// requestToken returns the token a request was made with, or nil for a session.
func requestToken(r *http.Request) *PortalToken {
	t, _ := r.Context().Value(ctxPortalToken).(*PortalToken)
	return t
}

// bearerPortalToken returns the portal token a request presents.
//
// A request that carries a session cookie, even one that no longer works, is
// always treated as a browser's: the header is ignored, so that adding one can
// never take a request out from under the CSRF check.
func bearerPortalToken(r *http.Request) (string, bool) {
	if _, err := r.Cookie(sessionCookie); err == nil {
		return "", false
	}
	scheme, secret, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	secret = strings.TrimSpace(secret)
	return secret, strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(secret, portalTokenPrefix)
}

// serveToken runs a portal route for a request that presents a portal token.
func (a *Admin) serveToken(rw http.ResponseWriter, r *http.Request, secret string, next http.HandlerFunc) {
	w := &tokenResponse{ResponseWriter: rw}
	w.Header().Set("Cache-Control", "no-store")
	t, u, err := a.authenticateToken(secret)
	if err != nil {
		a.log.Warn("admin: portal token refused", "reason", err, "ip", a.clientIP(r))
		w.Header().Set("WWW-Authenticate", `Bearer realm="llmesh portal"`)
		http.Error(w, "this token is not valid: it is unknown, expired or revoked, or its owner is disabled", http.StatusUnauthorized)
		return
	}
	route := findTokenRoute(r.Method, r.URL.Path)
	if route == nil {
		http.Error(w, r.Method+" "+r.URL.Path+" does not accept portal tokens", http.StatusForbidden)
		return
	}
	if !slices.ContainsFunc(t.Permissions, func(p authz.Permission) bool { return slices.Contains(route.Actions, p.Action) }) {
		http.Error(w, "this token does not have the permission "+strings.Join(route.Actions, " or "), http.StatusForbidden)
		return
	}
	subject, err := a.state.SubjectFor(u.Username)
	if err != nil {
		a.log.Error("admin: portal token owner could not be read", "user", u.Username, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	a.state.touch("portal_tokens", "token_hash", t.TokenHash)
	ctx := context.WithValue(r.Context(), ctxUser, u)
	ctx = context.WithValue(ctx, ctxSubject, subject)
	ctx = context.WithValue(ctx, ctxPortalToken, &t)
	next(w, r.WithContext(ctx))
}

func (a *Admin) authenticateToken(secret string) (PortalToken, User, error) {
	hash := HashSecret(secret)
	t, err := a.state.portalToken(hash)
	switch {
	case err != nil:
		return PortalToken{}, User{}, errors.New("no such token")
	case subtle.ConstantTimeCompare([]byte(t.TokenHash), []byte(hash)) != 1:
		return PortalToken{}, User{}, errors.New("no such token")
	case t.Unreadable:
		return PortalToken{}, User{}, fmt.Errorf("the stored permissions or expiry of %s/%s are unreadable", t.Owner, t.Name)
	case t.Expired():
		return PortalToken{}, User{}, fmt.Errorf("%s/%s has expired", t.Owner, t.Name)
	}
	u, ok := a.state.LookupUser(t.Owner)
	if !ok || u.Disabled {
		return PortalToken{}, User{}, fmt.Errorf("the owner of %s/%s is disabled or gone", t.Owner, t.Name)
	}
	return t, u, nil
}

// actor names who is making a request, for the audit log: the user, and the
// token if one is acting for them.
func actor(r *http.Request) string {
	u := ctxGetUser(r).Username
	if t := requestToken(r); t != nil {
		return u + " (token " + t.Name + ")"
	}
	return u
}

// --- Responses ---

// tokenResponse answers in JSON what the portal's handlers would show a person.
type tokenResponse struct {
	http.ResponseWriter
	status int
}

func (w *tokenResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status >= 400 {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Del("Content-Length")
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write passes data on. An error is what http.Error writes, a line of text, and
// goes out as {"error": ...}.
func (w *tokenResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status >= 400 {
		msg, _ := json.Marshal(map[string]string{"error": strings.TrimSpace(string(p))})
		if _, err := w.ResponseWriter.Write(append(msg, '\n')); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *tokenResponse) json(v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// done reports an action that succeeded with nothing more to say.
func (w *tokenResponse) done(message string) {
	out := map[string]any{"ok": true}
	if message != "" {
		out["message"] = message
	}
	w.json(out)
}

// page answers with the substance of a portal page: its error, its notice, the
// secret it shows once, or what it lists.
func (w *tokenResponse) page(data any) {
	var base basePage
	var formError string
	var secret map[string]any
	var list any
	switch p := data.(type) {
	case APIKeysPage:
		base, formError, list = p.basePage, p.FormError, map[string]any{"keys": keysJSON(p)}
		if p.NewKey != "" {
			secret = map[string]any{"ok": true, "key": p.NewKey, "key_hash": HashSecret(p.NewKey)}
		}
	case ClientTokensPage:
		base, formError, list = p.basePage, p.FormError, map[string]any{"clients": clientsJSON(p)}
		if p.NewToken != "" {
			secret = map[string]any{"ok": true, "token": p.NewToken, "token_hash": HashSecret(p.NewToken)}
		}
	case SettingsPage:
		base = p.basePage
	case TeamsPage:
		base = p.basePage
	}
	switch {
	case base.Error != "" || formError != "":
		http.Error(w, base.Error+formError, http.StatusBadRequest)
	case secret != nil:
		w.json(secret)
	case base.Flash != "":
		w.done(base.Flash)
	case list != nil:
		w.json(list)
	default:
		http.Error(w, "this page is not available to portal tokens", http.StatusForbidden)
	}
}

type keyJSON struct {
	KeyHash        string     `json:"key_hash"`
	Prefix         string     `json:"prefix"`
	Owner          string     `json:"owner"`
	Label          string     `json:"label"`
	Priority       string     `json:"priority"`
	MaxConcurrent  int        `json:"max_concurrent"`
	ScopeModels    []string   `json:"scope_models,omitempty"`
	ScopeEndpoints []string   `json:"scope_endpoints,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      *time.Time `json:"expires_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
}

func timeOrNull(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func keysJSON(p APIKeysPage) []keyJSON {
	out := make([]keyJSON, 0, len(p.Keys))
	for _, k := range p.Keys {
		out = append(out, keyJSON{k.KeyHash, k.KeyPrefix, k.Owner, k.Label, k.Priority, k.MaxConcurrent,
			k.Scope.Models, k.Scope.Endpoints, k.CreatedAt, timeOrNull(k.ExpiresAt), timeOrNull(k.LastUsedAt)})
	}
	return out
}

type clientJSON struct {
	TokenHash  string     `json:"token_hash"`
	Prefix     string     `json:"prefix"`
	Owner      string     `json:"owner"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	Sharing    string     `json:"sharing"`
	Models     []string   `json:"models"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func clientsJSON(p ClientTokensPage) []clientJSON {
	rows := p.Tokens
	for _, g := range p.Groups {
		rows = append(rows, g.Tokens...)
	}
	out := make([]clientJSON, 0, len(rows))
	for _, t := range rows {
		models := make([]string, 0, len(t.Models))
		for _, m := range t.Models {
			models = append(models, m.Name)
		}
		out = append(out, clientJSON{t.TokenHash, t.TokenPrefix, t.Owner, t.Name, t.Status, t.SharingMode,
			models, t.CreatedAt, timeOrNull(t.LastUsedAt)})
	}
	return out
}

// --- Settings > Account ---

// tokenPermissionChoices lists what the signed-in user can give a token: each
// permission a token may have that they hold themselves.
func (a *Admin) tokenPermissionChoices(r *http.Request) []PermissionGroup {
	var out []PermissionGroup
	for _, g := range permissionGroups() {
		g.Permissions = slices.DeleteFunc(slices.Clone(g.Permissions), func(name string) bool {
			p, err := authz.ParsePermission(name)
			return err != nil || !tokenAction(p.Action) || !a.canGiveToken(r, p)
		})
		if len(g.Permissions) > 0 {
			sort.Slice(g.Permissions, func(i, j int) bool { return permissionOrder(g.Permissions[i]) < permissionOrder(g.Permissions[j]) })
			out = append(out, g)
		}
	}
	return out
}

// permissionOrder sorts an action's scopes from narrow to wide.
func permissionOrder(name string) string {
	return strings.NewReplacer(".own", ".0", ".team", ".1", ".any", ".2").Replace(name)
}

// canGiveToken reports whether the user holds a permission as things stand. It
// is a check on the form, not the guard: can asks again on every request.
func (a *Admin) canGiveToken(r *http.Request, p authz.Permission) bool {
	if p.Scope != authz.ScopeTeam {
		return a.holdsPermission(r, p)
	}
	typ, _, _ := strings.Cut(p.Action, ".")
	return slices.ContainsFunc(a.subject(r).Teams, func(team string) bool {
		return a.can(r, p.Action, authz.Resource{Type: typ, Owner: teamPrincipal(team), Team: team})
	})
}

// A name goes into the audit log beside the user's, so it is kept plain.
var portalTokenName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,47}$`)

func (a *Admin) handlePortalTokenCreate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	secret, field, msg := a.createPortalToken(r, u)
	if field != "" {
		atField(w, field)
	}
	a.renderSettingsWith(w, r, u, "", msg, func(p *SettingsPage) { p.NewPortalToken = secret })
}

func (a *Admin) createPortalToken(r *http.Request, u User) (secret, field, errMsg string) {
	const failed = "Token not created: "
	if err := r.ParseForm(); err != nil {
		return "", "", failed + "the form could not be read."
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if !portalTokenName.MatchString(name) {
		return "", "name", failed + "give it a name of up to 48 letters, digits, spaces, dots, dashes and underscores."
	}
	days, err := strconv.Atoi(r.PostFormValue("expires_days"))
	if err != nil || days < 1 || days > maxPortalTokenDays {
		return "", "expires_days", failed + fmt.Sprintf("it must expire in 1 to %d days.", maxPortalTokenDays)
	}
	if len(r.PostForm["perm"]) == 0 {
		return "", "perm", failed + "tick at least one permission."
	}
	perms, err := parseTokenPermissions(r.PostForm["perm"])
	if err != nil {
		return "", "perm", failed + err.Error() + "."
	}
	for _, p := range perms {
		if !a.canGiveToken(r, p) {
			return "", "perm", failed + "you do not hold the permission " + p.String() + "."
		}
	}
	if secret, err = GenPortalTokenValue(u.Username); err != nil {
		return "", "", failed + "no secret could be generated."
	}
	now := time.Now().UTC()
	t := PortalToken{TokenHash: HashSecret(secret), TokenPrefix: SecretPrefix(secret), Name: name, Owner: u.Username,
		Permissions: perms, CreatedAt: now, ExpiresAt: now.AddDate(0, 0, days)}
	if err := a.state.AddPortalToken(t); err != nil {
		msg, field := failed+err.Error()+".", ""
		tokens, _ := a.state.PortalTokens(u.Username)
		for _, old := range tokens {
			if old.Name == name {
				field = "name"
				msg += unseenSecret(old.CreatedAt, "revoke it and create it again")
			}
		}
		return "", field, msg
	}
	a.audit(r, "portal_token.create", fmt.Sprintf("%s for %d days: %s", name, days, joinPermissions(perms)))
	return secret, "", ""
}

func joinPermissions(perms []authz.Permission) string {
	names := make([]string, len(perms))
	for i, p := range perms {
		names[i] = p.String()
	}
	return strings.Join(names, " ")
}

func (a *Admin) handlePortalTokenRevoke(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	name, err := a.state.RevokePortalToken(u.Username, r.PostFormValue("token_hash"))
	switch {
	case err != nil:
		a.renderSettings(w, r, u, "", "Token not revoked: "+err.Error())
	case name == "":
		a.renderSettings(w, r, u, "", "You have no such token. It may have been revoked already.")
	default:
		a.audit(r, "portal_token.revoke", name)
		a.renderSettings(w, r, u, "Token "+name+" revoked.", "")
	}
}

// audit records an action by whoever is making the request.
func (a *Admin) audit(r *http.Request, action, target string) {
	a.state.RecordAudit(actor(r), action, target, a.clientIP(r))
}
