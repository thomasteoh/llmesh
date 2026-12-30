package admin

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
	"llmesh/router/internal/hub"
	"llmesh/router/internal/stats"
)

// clientStatusBadge is the single source of truth for how a client token's
// connection state maps to a status key, CSS badge class, and display label.
// Used by both the server-rendered pages and the dashboard JSON API so the
// badge never has to be reconstructed in JavaScript.
func clientStatusBadge(connCount int, hasLastSeen bool) (status, class, label string) {
	switch {
	case connCount == 1:
		return "connected", "ok", "● connected"
	case connCount > 1:
		s := fmt.Sprintf("%d connected", connCount)
		return s, "ok", "● " + s
	case hasLastSeen:
		return "offline", "warn", "○ offline"
	default:
		return "never_connected", "", "○ never connected"
	}
}

// --- Shared page data types ---

type basePage struct {
	Page     string
	Username string
	// Can holds the viewer's router-wide capabilities, keyed with '_' for
	// '.' ("alias_manage"); see Admin.capabilities.
	Can map[string]bool
	// RoleBadge names the viewer's senior role when it is not plain member.
	RoleBadge     string
	Flash         string
	Error         string
	CSRFToken     string
	RouterVersion string
	Name          string
	Host          string
}

// StatRow is a named row in the token usage panel.
type StatRow struct {
	Name             string
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
}

type DashboardPage struct {
	basePage
	dashboardCounts
	Models     []ModelViewRow // what is served, as the viewer can use it
	Clients    []ClientRow
	QueueItems []QueuedJobRow // the waiting requests the viewer may see
}

// dashboardCounts are the figures at the top of the Dashboard. Each counts
// only what the viewer may see, so it agrees with the page it links to.
type dashboardCounts struct {
	ActiveClients int
	APIKeyCount   int
	// TotalRequests is router-wide, so it is shown only where SeesAllUsage.
	TotalRequests int64
	SeesAllUsage  bool
}

// AliasesPage lists every alias the viewer can use, or manage.
type AliasesPage struct {
	basePage
	AliasChains []AliasChainRow
	Models      []ModelViewRow // offered when adding a target
	// CanManageAliases draws the controls; shared with the poll's fragment
	// data, which carries the same flag.
	CanManageAliases bool
	FormError        string
}

// AliasChainRow is one alias and its preference-ordered targets, for the
// fallback-chain UI. Presented alias-first because that is the direction a
// fallback reads; the per-model badges elsewhere show the same data inverted.
type AliasChainRow struct {
	Alias   string
	Targets []AliasTargetRow
	Tags    []string // what it does besides choosing a model
}

// AliasTargetRow is one model in an alias's chain, decorated for display.
type AliasTargetRow struct {
	Model string
	Tier  int // preference tier as stored; lower is preferred
	// Order is the tier's place in the chain in words. Stored tiers may skip
	// numbers, so the second to be tried is not always tier 1.
	Order string
	Live  bool // a connected client currently serves this model
	// Shared marks a target that shares its tier with another target, meaning the
	// two are load-spread rather than ordered. Worth surfacing, since it is the
	// one case where position in the list does not imply preference.
	Shared  bool
	CanUp   bool // not already first
	CanDown bool // not already last
}

type ClientRow struct {
	Name        string
	Connected   bool
	Status      string // "connected" | "offline" | "never_connected"
	StatusClass string // CSS badge class
	StatusLabel string // display label with symbol
	LastSeen    string
	// Models is the summary shown in the column; ModelsTitle is always the full
	// list, so summarising never costs the reader the detail.
	Models      string
	ModelsTitle string
	Version     string
}

type APIKeysPage struct {
	basePage
	Keys      []APIKey
	NewKey    string
	FormError string
	Users     []string // all usernames, for admin "create on behalf of" datalist
	CanCreate bool
	// SeesAllKeys and SeesTeamKeys say whose keys the list holds besides the
	// viewer's own.
	SeesAllKeys  bool
	SeesTeamKeys bool
	Revocable    map[string]bool // by key hash
	// CanSetPriority offers the priority choice when creating a key.
	CanSetPriority bool
	Budgets        map[string]BudgetView // by key hash
	// OwnBudget is the limit on everything the viewer's keys use together.
	OwnBudget BudgetView
}

// ClientUserGroup groups a user's client tokens for the admin view.
type ClientUserGroup struct {
	Username string
	HasLive  bool // true if any token has a live connection
	Tokens   []ClientTokenRow
}

type ClientTokensPage struct {
	basePage
	Groups    []ClientUserGroup // the tokens the viewer may see, by owner
	NewToken  string
	FormError string
	CanCreate bool
	Users     []string // all usernames, for admin "create on behalf of" datalist
}

type ConnectedClientRow struct {
	// ID identifies this connection in the rendered markup. Name is what the
	// page shows, but it is only unique within an owner, so the page's script
	// keys everything it patches on ID instead.
	ID            string
	Name          string
	Version       string
	IsRouter      bool // true when Version starts with "router/" (downstream router, not a genuine client)
	InFlight      int
	MaxConcurrent int
	Jobs          []InFlightJobRow
}

// InFlightJobRow is a single in-flight job for display on the clients page.
type InFlightJobRow struct {
	ID              string
	Owner           string
	APIKeyLabel     string
	Model           string
	EnqueuedAt      string
	DispatchedAtISO string // RFC3339, for JS elapsed computation
	FirstChunkAtISO string // RFC3339; empty while still processing
	TTFTMs          int    // time-to-first-token in ms; 0 while processing
	DeltaCount      int    // tokens generated so far
	WordCount       int
	Priority        string // "high" | "low" | "" (normal — no badge)
	Attempts        int    // > 1 means job has been retried
	StatsStr        string // pre-rendered static stats for initial display
	Phase           string // "processing" | "generating"
	CanCancel       bool
	CSRFToken       string // for the cancel form when this row is rendered on its own
}

// QueuedJobRow is a single queued (waiting) job for display on the dashboard.
type QueuedJobRow struct {
	ID            string
	Owner         string
	APIKeyLabel   string
	Model         string
	Priority      string
	EnqueuedAt    string
	EnqueuedAtISO string // RFC3339, for JS elapsed computation
	WordCount     int
	CanCancel     bool // true only for admins
}

// ClientModelRow is everything the Clients page shows about one model on one
// client token: whether it is being served right now, the slot policy for it,
// and how it has recently performed.
//
// These three used to be three stacked lists, each enumerating model names
// independently — so a machine serving three models printed nine model names,
// and a reader had to match them up by eye across the lists. They are one row
// per model instead. The three sources do not cover the same models, which is
// why this is a union rather than a join: a model can be live with no traffic
// yet, carry a slot limit after the client stopped advertising it, or appear in
// the performance window having since been removed. Columns that do not apply
// are left blank.
type ClientModelRow struct {
	Name string
	// Live is false for a model that appears only because it has a slot limit
	// or recent traffic; no connected client currently offers it.
	Live bool
	// ServedBy names the connections offering this model, and is populated only
	// when the token has more than one connection. With a single connection it
	// would repeat that connection's name on every row.
	ServedBy   string
	OwnerSlots int // 0 = fully shared
	// Conns is how many of the token's connections serve this model.
	Conns   int
	Context contextWindow
	// Recent performance, empty when the model saw no traffic in the window.
	Requests  int64
	GenTPS    string
	PromptTPS string
	AvgTTFT   string
}

type ClientTokenRow struct {
	ClientToken
	Status      string
	StatusClass string // CSS badge class
	StatusLabel string // display label with symbol
	LastSeen    string
	IsRouter    bool             // true when any live connection is a downstream router (version "router/…")
	Models      []ClientModelRow // one row per model: liveness, slot policy and recent performance
	Connections []ConnectedClientRow
	CSRFToken   string // for use in named sub-templates
	// Perf is this machine's recent inference performance, or nil when it has
	// served no requests in the window.
	Perf *ClientPerfRow

	// Sharing: the preset in effect and the Advanced fields, and whether the
	// viewer may change them.
	SharingMode     string // "private", "idle", or "shared"
	SharingWith     string // comma-separated allowlist
	PerRequesterMax int
	ReservedDefault int // reserved slots for models not listed ("*")
	CanShare        bool
	CanRevoke       bool
}

// buildConnRow assembles one live connection and the jobs it is running. Shared
// by the Clients page and the connections API so a connection inserted by the
// page's script carries the same fields, and the same cancel permissions, as one
// the server rendered.
func (a *Admin) buildConnRow(r *http.Request, ci hub.ConnectedClientInfo, t ClientToken, csrf string) ConnectedClientRow {
	var jobs []InFlightJobRow
	for _, rec := range a.hub.InFlightJobsByClientID(ci.ID) {
		_, canCancel := a.jobAccess(r, rec.Req.ID, rec.Req.Owner, t.Owner)
		jobs = append(jobs, buildInFlightJobRow(rec, csrf, canCancel))
	}
	return ConnectedClientRow{
		ID:            ci.ID,
		Name:          ci.Name,
		Version:       ci.Version,
		IsRouter:      strings.HasPrefix(ci.Version, "router/"),
		InFlight:      ci.InFlight,
		MaxConcurrent: ci.MaxConcurrent,
		Jobs:          jobs,
	}
}

// perModelReserved is a sharing setting's per-model reservations, for the
// model rows; the every-model one ("*") has its own field on the sharing form.
func perModelReserved(sh *authz.Sharing) map[string]int {
	if sh == nil {
		return nil
	}
	out := make(map[string]int, len(sh.ReservedSlots))
	for m, n := range sh.ReservedSlots {
		if m != "*" {
			out[m] = n
		}
	}
	return out
}

// buildClientModelRows merges what a token serves now, what slot policy applies
// to it, and how it has recently performed into one row per model.
//
// Liveness comes from the connections rather than a separate hub lookup: the
// union of their models is the same set, and it saves taking the hub lock twice
// for one page row.
func buildClientModelRows(conns []hub.ConnectedClientInfo, ownerSlots map[string]int, perf *ClientPerfRow) []ClientModelRow {
	rows := make(map[string]*ClientModelRow)
	row := func(name string) *ClientModelRow {
		if r, ok := rows[name]; ok {
			return r
		}
		r := &ClientModelRow{Name: name}
		rows[name] = r
		return r
	}

	// Naming connections per model only tells the reader something when there is
	// more than one to tell apart; with one it repeats that name on every row.
	// Deduplicated because connection names are unique only within an owner, and
	// the same name twice in one cell reads as a rendering fault.
	served := make(map[string]map[string]bool)
	nameConns := len(conns) > 1
	for _, ci := range conns {
		for _, m := range ci.Models {
			row(m).Live = true
			if !nameConns {
				continue
			}
			if served[m] == nil {
				served[m] = make(map[string]bool)
			}
			served[m][ci.Name] = true
		}
	}
	for m, slots := range ownerSlots {
		row(m).OwnerSlots = slots
	}
	if perf != nil {
		for _, pm := range perf.ByModel {
			r := row(pm.Name)
			r.Requests = pm.Requests
			r.GenTPS = pm.GenTPS
			r.PromptTPS = pm.PromptTPS
			r.AvgTTFT = pm.AvgTTFT
		}
	}

	out := make([]ClientModelRow, 0, len(rows))
	for name, r := range rows {
		names := make([]string, 0, len(served[name]))
		for conn := range served[name] {
			names = append(names, conn)
		}
		sort.Strings(names)
		r.ServedBy = strings.Join(names, ", ")
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	setModelContexts(out, conns)
	return out
}

// buildInFlightJobRow renders one live job for display. Shared by the Clients
// page and the jobs API so a row inserted by the page's script is built from the
// same fields, and by the same rules, as one the server rendered — the API hands
// back this row run through the job-row template rather than letting the script
// assemble its own markup.
func buildInFlightJobRow(rec hub.InFlightRecord, csrf string, canCancel bool) InFlightJobRow {
	phase := "processing"
	var firstChunkAtISO string
	var ttftMs int
	if fc := rec.FirstChunkAt(); fc != nil {
		phase = "generating"
		firstChunkAtISO = fc.UTC().Format(time.RFC3339)
	}
	// Output means generating either way, but only a streaming request
	// has a TTFT to show; see hub.InFlightRecord.FirstTokenAt.
	if ft := rec.FirstTokenAt(); ft != nil {
		ttftMs = int(ft.Sub(rec.DispatchedAt).Milliseconds())
	}
	var statParts []string
	if ttftMs > 0 {
		statParts = append(statParts, fmt.Sprintf("ttft %.1fs", float64(ttftMs)/1000))
	}
	if dc := rec.DeltaCount(); dc > 0 {
		statParts = append(statParts, fmt.Sprintf("%d tok", dc))
	}
	if rec.Req.WordCount > 0 {
		statParts = append(statParts, fmt.Sprintf("%dw in", rec.Req.WordCount))
	}
	statsStr := ""
	if len(statParts) > 0 {
		statsStr = " · " + strings.Join(statParts, " · ")
	}
	priority := ""
	switch rec.Req.Priority {
	case types.PriorityHigh:
		priority = "high"
	case types.PriorityLow:
		priority = "low"
	}
	return InFlightJobRow{
		ID:              rec.Req.ID,
		Owner:           rec.Req.Owner,
		APIKeyLabel:     rec.Req.APIKeyLabel,
		Model:           rec.Req.Model,
		EnqueuedAt:      humanTime(rec.Req.EnqueuedAt),
		DispatchedAtISO: rec.DispatchedAt.UTC().Format(time.RFC3339),
		FirstChunkAtISO: firstChunkAtISO,
		TTFTMs:          ttftMs,
		DeltaCount:      int(rec.DeltaCount()),
		WordCount:       rec.Req.WordCount,
		Priority:        priority,
		Attempts:        rec.Req.Attempts,
		StatsStr:        statsStr,
		Phase:           phase,
		CanCancel:       canCancel,
		CSRFToken:       csrf,
	}
}

// clientPerfWindow is how far back the Clients page summarises each machine's
// performance. Short enough to reflect the machine's current state (model loaded,
// thermal state, competing load) rather than its history.
const clientPerfWindow = 24 * time.Hour

// ClientPerfRow is a client machine's recent inference performance, pre-formatted
// for display. Empty strings render as an em-dash rather than a misleading zero.
type ClientPerfRow struct {
	Requests   int64
	GenTPS     string // token generation speed, e.g. "38.4 tok/s"
	PromptTPS  string // prompt evaluation speed
	Cached     string // share of prompt tokens reused from the backend's cache
	AvgTTFT    string // mean time to first token
	MaxTTFT    string // worst time to first token
	AvgTotal   string // mean end-to-end duration
	MaxTotal   string // worst end-to-end duration
	AvgQueue   string // mean wait for a free slot on this machine
	ByModel    []ModelPerfRow
	Est        bool   // true when some samples were router-observed, not backend-reported
	WindowDesc string // human label for the measurement window, e.g. "24h"
}

// ModelPerfRow is one model's performance on a particular client machine.
type ModelPerfRow struct {
	Name      string
	Requests  int64
	GenTPS    string
	PromptTPS string
	AvgTTFT   string
}

// formatTPS renders a tokens-per-second figure, or "" when unmeasured. Prompt
// evaluation routinely runs into the thousands, so large values are abbreviated.
func formatTPS(v float64) string {
	switch {
	case v <= 0:
		return ""
	case v >= 1000:
		return fmt.Sprintf("%.1fk tok/s", v/1000)
	case v >= 100:
		return fmt.Sprintf("%.0f tok/s", v)
	default:
		return fmt.Sprintf("%.1f tok/s", v)
	}
}

// formatPct renders a share, or "" for none, which backends that do not report
// it cannot be told apart from.
func formatPct(v float64) string {
	switch {
	case v <= 0:
		return ""
	case v < 1:
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", v)
}

// formatMS renders a millisecond duration at a sensible precision, or "" when
// unmeasured. Sub-second values stay in ms; longer ones read better as seconds.
func formatMS(v float64) string {
	switch {
	case v <= 0:
		return ""
	case v < 1000:
		return fmt.Sprintf("%.0f ms", v)
	case v < 60000:
		return fmt.Sprintf("%.1f s", v/1000)
	default:
		return fmt.Sprintf("%.1f min", v/60000)
	}
}

// newClientPerfRow formats a client's counters for display, returning nil when the
// machine served nothing in the window.
func newClientPerfRow(p PerfStats, byModel map[string]PerfStats) *ClientPerfRow {
	if p.Samples == 0 {
		return nil
	}
	row := &ClientPerfRow{
		Requests:   p.Samples,
		GenTPS:     formatTPS(p.GenTokensPerSec()),
		PromptTPS:  formatTPS(p.PromptTokensPerSec()),
		Cached:     formatPct(p.CachedPct()),
		AvgTTFT:    formatMS(p.AvgTTFTMS()),
		MaxTTFT:    formatMS(p.TTFTMSMax),
		AvgTotal:   formatMS(p.AvgTotalMS()),
		MaxTotal:   formatMS(p.TotalMSMax),
		AvgQueue:   formatMS(p.AvgQueueMS()),
		Est:        p.BackendSamples < p.Samples,
		WindowDesc: "24h",
	}
	for name, mp := range byModel {
		if mp.Samples == 0 {
			continue
		}
		row.ByModel = append(row.ByModel, ModelPerfRow{
			Name:      name,
			Requests:  mp.Samples,
			GenTPS:    formatTPS(mp.GenTokensPerSec()),
			PromptTPS: formatTPS(mp.PromptTokensPerSec()),
			AvgTTFT:   formatMS(mp.AvgTTFTMS()),
		})
	}
	sort.Slice(row.ByModel, func(i, j int) bool { return row.ByModel[i].Name < row.ByModel[j].Name })
	return row
}

type SettingsPage struct {
	basePage
	Users   []UserRow
	Opt     types.RequestOptimization
	Context ContextReport
	// OptDefaults are the numbers a cleared field goes back to.
	OptDefaults types.OptimizationTuning
	// OpenForm is the id of the form to show open, because the server has just
	// refused what it sent.
	OpenForm string
	// PortalHost is the admin-set host override (empty when unset). The resolved
	// value in effect is basePage.Host; this is the raw stored override so the
	// form shows blank when the host is auto-detected rather than pinned.
	PortalHost string
	Pricing    []ModelPricingRow
	Currency   string
	// Auth is the router-wide sign-in configuration. It also carries the
	// viewer's own identities, which the Account page shows.
	Auth AuthSettings

	// Access management: every role (for the Users tab's picker and the Roles
	// tab), and the permission catalogue for the role editor.
	Roles            []RoleOption
	PermissionGroups []PermissionGroup

	// The Webhooks tab. OpenWebhook is the one to show unfolded.
	Webhooks         []WebhookRow
	NewWebhook       WebhookRow
	NewWebhookSecret string
	OpenWebhook      int64
	KeepsRequestLog  bool

	// ModelRules are the model-access policies, for the Model access tab.
	ModelRules []ModelRuleRow

	// The Policies tab: every policy, a starting template, the simulator's
	// inputs and last result, the action catalogue, and recent denials.
	Policies       []PolicyRow
	PolicyTemplate string
	SimForm        SimForm
	Sim            *SimResult
	Actions        []string
	Denials        []Denial
}

// AuthSettings is the settings page's view of alternative sign-in.
//
// The two secrets are represented by HasSecret/HasPassword booleans rather than
// their values. A secret that is never sent to the browser cannot be read out of
// a page source, a screenshot, or a proxy log, and an admin has no reason to
// read one back — only to replace it.
type AuthSettings struct {
	// Providers is one entry per federated sign-in provider, in a fixed order,
	// so the page renders a card per provider from a loop rather than a block
	// per provider that has to be copied to add one.
	Providers []OAuthProviderSettings

	SMTPEnabled     bool
	SMTPHost        string
	SMTPPort        int
	SMTPUsername    string
	SMTPHasPassword bool
	SMTPFrom        string
	SMTPSecurity    string
	SMTPConfigured  bool

	// The viewing user's own email identity. Their provider identities are on
	// the matching OAuthProviderSettings entry.
	Email         string
	EmailVerified bool
}

// AnyProviderConfigured reports whether any federated sign-in is on, which is
// what decides whether the account page shows a provider section at all.
func (a AuthSettings) AnyProviderConfigured() bool {
	for _, p := range a.Providers {
		if p.Configured {
			return true
		}
	}
	return false
}

// OAuthProviderSettings is one provider's card: the router-wide configuration
// an admin edits, and whether the viewing user has linked their own account.
type OAuthProviderSettings struct {
	Key         string
	Name        string
	Enabled     bool
	ClientID    string
	HasSecret   bool
	Configured  bool
	CallbackURL string
	// Scope and ConsoleHint orient an admin registering the app: what the
	// router will ask the provider for, and where to go to create it.
	Scope       string
	ConsoleHint string

	// OIDC is set on the generic OpenID Connect card, which also asks for an
	// issuer, a display name, and a token authentication method, and shows
	// whether discovery has found the provider's endpoints.
	OIDC           bool
	OIDCIssuer     string
	OIDCName       string
	OIDCAuthMethod string
	OIDCDiscovered bool
	OIDCScopes     string
	OIDCRolesClaim string
	OIDCProvision  bool
	OIDCRoleMap    string // name=value lines
	OIDCGroups     string
	OIDCTeamMap    string
	OIDCAttrMap    string
	OIDCRevalidate int
	// Token sign-in: the allowed subjects one per line, the role they get,
	// and accounts left by releases that did not scope them to an issuer.
	OIDCMachineSubjects string
	OIDCMachineRole     string
	OIDCUnscoped        []string

	// The viewing user's own link.
	Linked bool
	Label  string
}

// ModelPricingRow is one model's token rate, as displayed and edited.
type ModelPricingRow struct {
	Model string
	// InputRate and OutputRate are the stored rates formatted for a text input
	// (blank when zero), so the form round-trips what the admin typed.
	InputRate  string
	OutputRate string
	// CachedRate is blank when cached prompt tokens cost the input rate, and
	// "0" when they are free.
	CachedRate string
	Basis      string // BasisActual | BasisEstimated
	IsActual   bool   // precomputed; templates cannot compare strings inline
	Configured bool   // a pricing row exists, even if it sets a zero rate
	Live       bool   // a connected client currently serves this model
}

// modelPricingRows lists every model worth pricing: those with a rate already,
// those being served right now, and those that merely appear in usage history.
// All three matter. A live-but-unpriced model is silently missing from every cost
// total until someone prices it, and a model only present in history still owns
// its share of a past bill — since rates apply retroactively, leaving it out
// would make that share unreachable from the portal.
func modelPricingRows(pricing map[string]ModelPricing, liveModels, usageModels []string) []ModelPricingRow {
	live := make(map[string]bool, len(liveModels))
	for _, m := range liveModels {
		live[m] = true
	}
	capacity := len(pricing) + len(liveModels) + len(usageModels)
	seen := make(map[string]bool, capacity)
	rows := make([]ModelPricingRow, 0, capacity)
	add := func(model string) {
		if seen[model] {
			return
		}
		seen[model] = true
		p, configured := pricing[model]
		basis := validBasis(p.Basis)
		rows = append(rows, ModelPricingRow{
			Model:      model,
			InputRate:  FormatRatePerMtok(p.InputPPM),
			OutputRate: FormatRatePerMtok(p.OutputPPM),
			CachedRate: formatCachedRate(p.CachedPPM),
			Basis:      basis,
			IsActual:   basis == BasisActual,
			Configured: configured,
			Live:       live[model],
		})
	}
	for m := range pricing {
		add(m)
	}
	for _, m := range liveModels {
		add(m)
	}
	for _, m := range usageModels {
		add(m)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Model < rows[j].Model })
	return rows
}

type UserRow struct {
	User
	IsSelf bool
	// Roles are the user's router-wide role ids.
	Roles []string
	// Attrs is the user's attributes as "key=value" lines, for the editor.
	Attrs  string
	Budget BudgetView
}

// aliasChainRows builds the preference-ordered view of every alias. liveModels is
// the set of models a connected client currently serves, used to mark targets
// that are reachable right now — the whole point of a fallback chain is knowing
// which tier traffic is actually landing on.
func aliasChainRows(targets map[string][]types.AliasTarget, liveModels []string) []AliasChainRow {
	live := make(map[string]bool, len(liveModels))
	for _, m := range liveModels {
		live[m] = true
	}
	rows := make([]AliasChainRow, 0, len(targets))
	for alias, ts := range targets {
		out := make([]AliasTargetRow, 0, len(ts))
		place := 0
		for i, t := range ts {
			if i == 0 || ts[i-1].Priority != t.Priority {
				place++
			}
			shared := (i > 0 && ts[i-1].Priority == t.Priority) ||
				(i+1 < len(ts) && ts[i+1].Priority == t.Priority)
			out = append(out, AliasTargetRow{
				Model:   t.Model,
				Tier:    t.Priority,
				Order:   ordinal(place),
				Live:    live[t.Model],
				Shared:  shared,
				CanUp:   i > 0,
				CanDown: i+1 < len(ts),
			})
		}
		rows = append(rows, AliasChainRow{Alias: alias, Targets: out})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Alias < rows[j].Alias })
	return rows
}

// ordinal writes a place in an order: 1st, 2nd, 3rd, 4th.
func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

func (a *Admin) newBasePage(page string, u User, r *http.Request) basePage {
	bp := basePage{
		Page:          page,
		Username:      u.Username,
		Can:           a.capabilities(r),
		RouterVersion: a.routerVersion,
		Name:          a.name,
		Host:          a.effectiveHost(r),
	}
	if role := topRole(a.subject(r)); role != authz.RoleMember {
		bp.RoleBadge = role
	}
	// Read the session's CSRF token (set once at login, stable for the session).
	// Session-scoped tokens let concurrent tabs for the same user operate independently.
	if c, err := r.Cookie(sessionCookie); err == nil {
		if token, ok := a.sessions.getCSRF(c.Value); ok {
			bp.CSRFToken = token
		}
	}
	return bp
}

// --- Dashboard ---

// filterQueueForUser returns only the queue items visible to u.
// Admins see all items; members see only their own.
func (a *Admin) filterQueue(r *http.Request, items []types.InferenceRequest) []types.InferenceRequest {
	if a.canAny(r, "job.view") {
		return items
	}
	var out []types.InferenceRequest
	for _, req := range items {
		if a.can(r, "job.view", ownedResource("job", req.ID, req.Owner)) {
			out = append(out, req)
		}
	}
	return out
}

// dashboardClientRows builds the Dashboard's client table. Shared by the page
// and the poll that refreshes it, so the two cannot come to describe the same
// fleet in different words. It lists the clients the user may view; the rest
// still count towards what the fleet serves.
func (a *Admin) dashboardClientRows(r *http.Request) []ClientRow {
	tokens := a.state.ClientTokensFor("", true)
	all := a.canDo(r, "fleet.view")
	// One snapshot for the whole table. Read per token, the count, models and
	// version each came from a separate lock, so a client disconnecting partway
	// through a row produced one that called it connected and then showed
	// neither models nor a version.
	states := a.hub.TokenStates()

	rows := make([]ClientRow, 0, len(tokens))
	// Each row's models are held back until the whole fleet is known, since
	// what is worth saying about one client depends on what the others serve.
	perRow := make([][]string, 0, len(tokens))
	fleet := make(map[string]bool)

	for _, t := range tokens {
		st := states[t.TokenHash]
		if !all && !a.can(r, "client.view", ownedResource("client", t.TokenHash, t.Owner)) {
			for _, m := range st.Models {
				fleet[m] = true
			}
			continue
		}
		row := ClientRow{Name: t.Owner + "/" + t.Name}
		row.Status, row.StatusClass, row.StatusLabel = clientStatusBadge(st.Connections, !st.LastSeen.IsZero())
		var mods []string
		if st.Connections > 0 {
			row.Connected = true
			mods = st.Models
			for _, m := range mods {
				fleet[m] = true
			}
			row.Version = st.Version
		} else if !st.LastSeen.IsZero() {
			row.LastSeen = humanTime(st.LastSeen)
		}
		rows = append(rows, row)
		perRow = append(perRow, mods)
	}

	for i := range rows {
		rows[i].Models, rows[i].ModelsTitle = summariseModels(perRow[i], fleet)
	}
	return rows
}

// summariseModels describes what one client serves, relative to what the fleet
// as a whole serves.
//
// Machines in a fleet usually run the same models, so spelling the list out on
// every row restated the fleet's models once per machine, directly under the
// card that had just listed them — and buried the case actually worth seeing,
// the machine that is missing one. A client serving everything says so; one
// that is not is described by what it lacks, when that is the shorter thing to
// say. title carries the full list either way, so the exact answer is a hover
// away and nothing is actually hidden.
func summariseModels(mine []string, fleet map[string]bool) (label, title string) {
	if len(mine) == 0 {
		return "", ""
	}
	title = strings.Join(mine, ", ")
	// One model fleet-wide: there is nothing to contrast against, and naming it
	// is shorter than describing it.
	if len(fleet) < 2 {
		return title, title
	}
	if len(mine) == len(fleet) {
		return "all", title
	}

	have := make(map[string]bool, len(mine))
	for _, m := range mine {
		have[m] = true
	}
	missing := make([]string, 0, len(fleet)-len(mine))
	for m := range fleet {
		if !have[m] {
			missing = append(missing, m)
		}
	}
	sort.Strings(missing)
	if len(missing) < len(mine) {
		return "all except " + strings.Join(missing, ", "), title
	}
	return title, title
}

// countsFor builds the Dashboard's figures, given the client rows it lists.
// Shared by the page and its poll.
func (a *Admin) countsFor(r *http.Request, clients []ClientRow) dashboardCounts {
	c := dashboardCounts{APIKeyCount: len(a.visibleAPIKeys(r)), SeesAllUsage: a.canAny(r, "usage.view")}
	for _, row := range clients {
		if row.Connected {
			c.ActiveClients++
		}
	}
	if c.SeesAllUsage {
		c.TotalRequests = a.reqCount()
	}
	return c
}

// queueRows lists the waiting requests the viewer may see.
func (a *Admin) queueRows(r *http.Request) []QueuedJobRow {
	if a.queue == nil {
		return nil
	}
	canCancel := a.canDo(r, "queue.cancel")
	var rows []QueuedJobRow
	for _, req := range a.filterQueue(r, a.queue.Snapshot()) {
		rows = append(rows, QueuedJobRow{
			ID:            req.ID,
			Owner:         req.Owner,
			APIKeyLabel:   req.APIKeyLabel,
			Model:         req.Model,
			Priority:      priorityName(int(req.Priority)),
			EnqueuedAt:    humanTime(req.EnqueuedAt),
			EnqueuedAtISO: req.EnqueuedAt.UTC().Format(time.RFC3339),
			WordCount:     req.WordCount,
			CanCancel:     canCancel,
		})
	}
	return rows
}

func (a *Admin) handleDashboard(w http.ResponseWriter, r *http.Request) {
	clients := a.dashboardClientRows(r)
	a.render(w, "dashboard", DashboardPage{
		basePage:        a.newBasePage("dashboard", ctxGetUser(r), r),
		dashboardCounts: a.countsFor(r, clients),
		Models:          a.dashboardModels(r).Models,
		Clients:         clients,
		QueueItems:      a.queueRows(r),
	})
}

// --- API Keys ---

func (a *Admin) handleAPIKeys(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	a.renderAPIKeys(w, r, u, "", "")
}

func (a *Admin) renderAPIKeys(w http.ResponseWriter, r *http.Request, u User, newKey, formErr string) {
	a.renderAPIKeysWith(w, r, u, func(p *APIKeysPage) { p.NewKey, p.FormError = newKey, formErr })
}

func (a *Admin) renderAPIKeysWith(w http.ResponseWriter, r *http.Request, u User, adjust func(*APIKeysPage)) {
	page := APIKeysPage{
		basePage: a.newBasePage("api-keys", u, r),
		Keys:     a.visibleAPIKeys(r),
		Users:    a.ownerChoices(r, "key.create"),

		CanSetPriority: a.canSetKeyPriority(r),
	}
	page.CanCreate = len(page.Users) > 0 || a.can(r, "key.create", ownedResource("key", "", u.Username))
	page.SeesAllKeys, page.Revocable = a.canAny(r, "key.view"), map[string]bool{}
	for _, k := range page.Keys {
		page.SeesTeamKeys = page.SeesTeamKeys || strings.HasPrefix(k.Owner, "team:")
		page.Revocable[k.KeyHash] = a.can(r, "key.manage", ownedResource("key", k.KeyHash, k.Owner))
	}
	page.Budgets = a.keyBudgetViews(r, page.CSRFToken, page.Keys)
	page.OwnBudget = a.budgetViewer(r, "")(ownerBudgetView(u.Username, "", "", false),
		ownerSubject(u.Username), ownerSubject(u.Username), u.Username)
	adjust(&page)
	if !page.CanCreate {
		// There is no form to put the reason under.
		page.Error, page.FormError = page.FormError, ""
	}
	a.render(w, "api-keys", page)
}

func (a *Admin) handleAPIKeyCreate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	label := strings.TrimSpace(r.FormValue("label"))
	priority := r.FormValue("priority")
	if priority == "" {
		priority = "normal"
	}
	if label == "" {
		atField(w, "label")
		a.renderAPIKeys(w, r, u, "", "Label is required.")
		return
	}
	owner, msg := a.credentialOwner(r, "key.create", r.FormValue("for_user"))
	if msg != "" {
		atField(w, "for_user")
		a.renderAPIKeys(w, r, u, "", msg)
		return
	}
	switch priority {
	case "normal":
	case "high", "low":
		// Priority is a key limit; choosing it at creation takes the same
		// permission as changing it afterwards.
		if !a.can(r, "key.limits", ownedResource("key", "", owner)) {
			atField(w, "priority")
			a.renderAPIKeys(w, r, u, "", "You do not have permission to set a key's priority.")
			return
		}
	default:
		atField(w, "priority")
		a.renderAPIKeys(w, r, u, "", "Priority must be high, normal, or low.")
		return
	}
	keyVal, err := GenAPIKeyValue(secretOwnerPart(owner))
	if err != nil {
		a.renderAPIKeys(w, r, u, "", "Failed to generate key.")
		return
	}
	k := APIKey{
		Label:     label,
		Owner:     owner,
		KeyHash:   HashSecret(keyVal),
		KeyPrefix: SecretPrefix(keyVal),
		Priority:  priority,
		CreatedAt: time.Now().UTC(),
	}
	if owner != u.Username {
		k.CreatedBy = u.Username
	}
	for _, m := range strings.Split(r.FormValue("scope_models"), ",") {
		if m = strings.TrimSpace(m); m != "" {
			k.Scope.Models = append(k.Scope.Models, m)
		}
	}
	for _, e := range r.Form["scope_endpoints"] {
		switch e {
		case "/v1/chat/completions", "/v1/messages", "/v1/responses":
			k.Scope.Endpoints = append(k.Scope.Endpoints, e)
		}
	}
	switch days, _ := strconv.Atoi(r.FormValue("expires_days")); {
	case days < 0 || days > 3650:
		atField(w, "expires_days")
		a.renderAPIKeys(w, r, u, "", "Expiry must be between 0 (never) and 3650 days.")
		return
	case days > 0:
		k.ExpiresAt = k.CreatedAt.Add(time.Duration(days) * 24 * time.Hour)
	}
	if err := a.state.AddAPIKey(k); err != nil {
		msg := err.Error()
		for _, old := range a.state.APIKeysFor(owner, false) {
			if old.Label == label && (owner == u.Username || old.CreatedBy == u.Username) {
				if hint := unseenSecret(old.CreatedAt, "revoke it and create it again"); hint != "" {
					msg += "." + hint
				}
			}
		}
		atFieldOf(w, err)
		a.renderAPIKeys(w, r, u, "", msg)
		return
	}
	a.audit(r, "api_key.create", owner+"/"+label)
	a.renderAPIKeys(w, r, u, keyVal, "")
}

func (a *Admin) handleAPIKeyRevoke(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	keyHash := r.FormValue("key_hash")
	// Resolve the label before deletion so the audit entry names the key.
	k, ok := a.state.LookupAPIKeyByHash(keyHash)
	if !ok || !a.can(r, "key.manage", ownedResource("key", k.KeyHash, k.Owner)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target := k.Owner + "/" + k.Label
	if err := a.state.RevokeAPIKey(u.Username, keyHash, true); err != nil {
		a.log.Warn("admin: api key revoke failed", "actor", u.Username, "error", err)
		http.Error(w, "could not revoke the key: "+err.Error(), http.StatusInternalServerError)
		return
	}
	a.audit(r, "api_key.revoke", target)
	redirectOrRefresh(w, r, "/portal/api-keys")
}

// --- Clients ---

func (a *Admin) handleClientTokens(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	a.renderClientTokens(w, r, u, "", "")
}

func (a *Admin) renderClientTokens(w http.ResponseWriter, r *http.Request, u User, newToken, formErr string) {
	bp := a.newBasePage("clients", u, r)

	rawTokens := a.visibleClientTokens(r)

	// Recent performance per machine, fetched once for the whole page rather than
	// per row. Members see only the speed of their own requests; admins see the
	// machine's aggregate across every caller. A query failure degrades to a page
	// without the perf columns instead of a page that won't render.
	perfOwner := a.ownerScope(r, "usage.view")
	perfUntil := time.Now()
	perfSince := perfUntil.Add(-clientPerfWindow)
	perfByClient, err := a.state.PerfByClient(perfSince, perfUntil, perfOwner)
	if err != nil {
		a.log.Error("admin: client perf query", "error", err)
	}
	perfByClientModel, err := a.state.PerfByClientModel(perfSince, perfUntil, perfOwner)
	if err != nil {
		a.log.Error("admin: client model perf query", "error", err)
	}

	rows := make([]ClientTokenRow, 0, len(rawTokens))
	for _, t := range rawTokens {
		row := ClientTokenRow{ClientToken: t, CSRFToken: bp.CSRFToken}
		// Performance is keyed by the client's "owner/name", the same identity the
		// hub stamps onto each sample it records.
		clientLabel := t.Owner + "/" + t.Name
		row.Perf = newClientPerfRow(perfByClient[clientLabel], perfByClientModel[clientLabel])
		connInfos := a.hub.ConnectedClientsByToken(t.TokenHash)
		if len(connInfos) > 0 {
			row.Status, row.StatusClass, row.StatusLabel = clientStatusBadge(len(connInfos), false)
			for _, ci := range connInfos {
				conn := a.buildConnRow(r, ci, t, bp.CSRFToken)
				if conn.IsRouter {
					row.IsRouter = true
				}
				row.Connections = append(row.Connections, conn)
			}
		} else if ls := a.hub.LastSeenTime(t.TokenHash); !ls.IsZero() {
			row.Status, row.StatusClass, row.StatusLabel = clientStatusBadge(0, true)
			row.LastSeen = humanTime(ls)
		} else {
			row.Status, row.StatusClass, row.StatusLabel = clientStatusBadge(0, false)
		}
		sh := a.state.ClientSharing(t.TokenHash)
		row.Models = buildClientModelRows(connInfos, perModelReserved(sh), row.Perf)
		row.SharingMode = string(authz.ShareOpen)
		if sh != nil {
			row.SharingMode = string(sh.Mode)
			row.SharingWith = strings.Join(sh.With, ", ")
			row.PerRequesterMax = sh.PerRequesterMax
			row.ReservedDefault = sh.ReservedSlots["*"]
		}
		row.CanShare = a.can(r, "client.share", ownedResource("client", t.TokenHash, t.Owner))
		row.CanRevoke = a.can(r, "client.manage", ownedResource("client", t.TokenHash, t.Owner))
		rows = append(rows, row)
	}
	page := ClientTokensPage{
		basePage:  bp,
		NewToken:  newToken,
		FormError: formErr,
	}
	page.Users = a.ownerChoices(r, "client.create")
	page.CanCreate = len(page.Users) > 0 || a.can(r, "client.create", ownedResource("client", "", u.Username))
	page.Groups = buildClientGroups(rows)
	if !page.CanCreate {
		page.Error, page.FormError = page.FormError, ""
	}
	a.render(w, "clients", page)
}

func (a *Admin) handleClientTokenCreate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		atField(w, "name")
		a.renderClientTokens(w, r, u, "", "Name is required.")
		return
	}
	owner, msg := a.credentialOwner(r, "client.create", r.FormValue("for_user"))
	if msg != "" {
		atField(w, "for_user")
		a.renderClientTokens(w, r, u, "", msg)
		return
	}
	tokVal, err := GenClientTokenValue(secretOwnerPart(owner))
	if err != nil {
		a.renderClientTokens(w, r, u, "", "Failed to generate token.")
		return
	}
	t := ClientToken{
		Name:        name,
		Owner:       owner,
		TokenHash:   HashSecret(tokVal),
		TokenPrefix: SecretPrefix(tokVal),
		CreatedAt:   time.Now().UTC(),
	}
	if owner != u.Username {
		t.CreatedBy = u.Username
	}
	if err := a.state.AddClientToken(t); err != nil {
		msg := err.Error()
		for _, old := range a.state.ClientTokensFor(owner, false) {
			if old.Name == name && (owner == u.Username || old.CreatedBy == u.Username) {
				if hint := unseenSecret(old.CreatedAt, "revoke it and create it again"); hint != "" {
					msg += "." + hint
				}
			}
		}
		atFieldOf(w, err)
		a.renderClientTokens(w, r, u, "", msg)
		return
	}
	a.audit(r, "client_token.create", owner+"/"+name)
	a.renderClientTokens(w, r, u, tokVal, "")
}

func (a *Admin) handleClientTokenRevoke(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	tokenHash := r.FormValue("token_hash")
	t, ok := a.state.LookupClientTokenByHash(tokenHash)
	if !ok || !a.can(r, "client.manage", ownedResource("client", t.TokenHash, t.Owner)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target := t.Owner + "/" + t.Name
	if err := a.state.RevokeClientToken(u.Username, tokenHash, true); err != nil {
		a.log.Warn("admin: client token revoke failed", "actor", u.Username, "error", err)
		http.Error(w, "could not revoke the client: "+err.Error(), http.StatusInternalServerError)
		return
	}
	a.hub.CloseByToken(tokenHash)
	a.audit(r, "client_token.revoke", target)
	redirectOrRefresh(w, r, "/portal/clients")
}

func (a *Admin) handleClientTokenOwnerSlots(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	tokenHash := r.FormValue("token_hash")
	model := strings.TrimSpace(r.FormValue("model"))
	if model == "" {
		http.Error(w, "model is required", http.StatusBadRequest)
		return
	}
	if model == "any" {
		model = "*" // reserved slots name every model "*"
	}
	slotsStr := strings.TrimSpace(r.FormValue("slots"))
	slots := 0 // default: fully shared (remove reservation)
	if slotsStr != "" {
		n, err := strconv.Atoi(slotsStr)
		if err != nil || n < 0 {
			http.Error(w, "invalid slots value", http.StatusBadRequest)
			return
		}
		slots = n
	}
	t, ok := a.state.LookupClientTokenByHash(tokenHash)
	if !ok || !a.can(r, "client.share", ownedResource("client", t.TokenHash, t.Owner)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := a.state.SetClientReservedSlots(tokenHash, model, slots); err != nil {
		a.log.Warn("admin: owner slots update rejected", "actor", u.Username, "error", err)
		http.Error(w, "could not reserve slots: "+err.Error(), http.StatusBadRequest)
		return
	}
	a.hub.SetClientOwnerSlots(tokenHash, model, slots)
	a.audit(r, "client_token.reserved_slots",
		fmt.Sprintf("%s/%s %s=%d", t.Owner, t.Name, model, slots))
	redirectOrRefresh(w, r, "/portal/clients")
}

// handleClientTokenConfig serves a pre-filled config.yaml for the given token.
func (a *Admin) handleClientTokenConfig(w http.ResponseWriter, r *http.Request) {
	token := r.PostFormValue("token")
	if token == "" {
		http.Error(w, "token required", http.StatusBadRequest)
		return
	}
	ct, ok := a.state.LookupClientToken(token)
	if !ok {
		http.Error(w, "token not found", http.StatusNotFound)
		return
	}
	if !a.can(r, "client.view", ownedResource("client", ct.TokenHash, ct.Owner)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	yaml := fmt.Sprintf("router_url: \"%s://%s/ws/client\"\nrouter_token: \"%s\"\n# max_concurrent: 4        # optional - omit to auto-detect from llama.cpp slot count\nmodels:\n  - endpoint: \"http://localhost:8080\"   # model name auto-detected from this endpoint's /v1/models\n", a.clientScheme(r), a.effectiveHost(r), token)
	w.Header().Set("Content-Type", "application/x-yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="config.yaml"`)
	fmt.Fprint(w, yaml)
}

// clientScheme is the WebSocket scheme for a downloaded config: "ws" only when
// the browser itself says the portal was opened over plain HTTP. A proxy that
// ends TLS without saying so must not lead to a token sent in the clear.
func (a *Admin) clientScheme(r *http.Request) string {
	if !a.isSecure(r) && strings.HasPrefix(r.Header.Get("Origin"), "http://") {
		return "ws"
	}
	return "wss"
}

// handleShimConfig serves a pre-filled shim config.yaml for the given client token.
func (a *Admin) handleShimConfig(w http.ResponseWriter, r *http.Request) {
	token := r.PostFormValue("token")
	if token == "" {
		http.Error(w, "token required", http.StatusBadRequest)
		return
	}
	ct, ok := a.state.LookupClientToken(token)
	if !ok {
		http.Error(w, "token not found", http.StatusNotFound)
		return
	}
	if !a.can(r, "client.view", ownedResource("client", ct.TokenHash, ct.Owner)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	yaml := fmt.Sprintf(`router_url: "%s://%s/ws/client"
router_token: "%s"
max_concurrent: 4

models:
  # OpenAI example
  - name: "gpt-4o"
    context_size: 128000
    backend:
      type: http
      url: "https://api.openai.com"
      format: openai
      auth_type: bearer
      auth_value: "${OPENAI_API_KEY}"

  # Anthropic example
  - name: "claude-sonnet-4-5"
    context_size: 200000
    backend:
      type: http
      url: "https://api.anthropic.com"
      format: anthropic
      auth_type: header
      auth_header: x-api-key
      auth_value: "${ANTHROPIC_API_KEY}"

  # Command adapter example (uncomment and edit)
  # - name: "my-model"
  #   backend:
  #     type: command
  #     command: "/path/to/adapter.sh"
`, a.clientScheme(r), a.effectiveHost(r), token)
	w.Header().Set("Content-Type", "application/x-yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="shim-config.yaml"`)
	fmt.Fprint(w, yaml)
}

// --- Model Aliases ---

func (a *Admin) handleModelAliasCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// A script gets the reason as text; a person gets the page back with it.
	fail := func(msg string) {
		if _, token := w.(*tokenResponse); token {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		a.renderAliases(w, r, "Not added: "+msg)
	}
	alias := strings.TrimSpace(r.FormValue("alias"))
	model := strings.TrimSpace(r.FormValue("model"))
	// Blank tier means tier 0, so adding a second target to an alias load-spreads
	// by default rather than silently demoting it behind the first.
	tier := 0
	if v := strings.TrimSpace(r.FormValue("tier")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			atField(w, "tier")
			fail("tier must be a non-negative whole number")
			return
		}
		tier = n
	}
	if alias != "" && model != "" {
		if err := a.state.AddAliasWithPriority(alias, model, tier); err != nil {
			atField(w, "alias")
			fail(err.Error())
			return
		}
		a.audit(r, "alias.create",
			fmt.Sprintf("%s=%s@%d", alias, model, tier))
	}
	redirectOrRefresh(w, r, "/portal/aliases")
}

// handleModelAliasReorder promotes or demotes one target within its alias's
// preference chain.
func (a *Admin) handleModelAliasReorder(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	alias := strings.TrimSpace(r.FormValue("alias"))
	model := strings.TrimSpace(r.FormValue("model"))
	dir := r.FormValue("dir")
	delta := 0
	switch dir {
	case "up":
		delta = -1
	case "down":
		delta = 1
	default:
		http.Error(w, "dir must be up or down", http.StatusBadRequest)
		return
	}
	if alias == "" || model == "" {
		http.Error(w, "alias and model are required", http.StatusBadRequest)
		return
	}
	if err := a.state.MoveAliasTarget(alias, model, delta); err != nil {
		http.Error(w, "could not reorder alias: "+err.Error(), http.StatusBadRequest)
		return
	}
	a.audit(r, "alias.reorder", alias+"="+model+" "+dir)
	redirectOrRefresh(w, r, "/portal/aliases")
}

func (a *Admin) handleModelAliasDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	alias := r.FormValue("alias")
	model := r.FormValue("model")
	if model != "" {
		if err := a.state.DeleteAlias(alias, model); err != nil {
			http.Error(w, "could not delete alias: "+err.Error(), http.StatusBadRequest)
			return
		}
		a.audit(r, "alias.delete", alias+"="+model)
	} else {
		if err := a.state.DeleteAliasGroup(alias); err != nil {
			http.Error(w, "could not delete alias group: "+err.Error(), http.StatusBadRequest)
			return
		}
		a.audit(r, "alias.delete_group", alias)
	}
	// Back to the page the form was on.
	ref := r.FormValue("ref")
	if ref == "clients" {
		redirectOrRefresh(w, r, "/portal/clients")
		return
	}
	redirectOrRefresh(w, r, "/portal/aliases")
}

// --- Help ---

func (a *Admin) handleHelp(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	a.render(w, "help", struct {
		basePage
		TokenRoutes   []tokenRoute
		WebhookEvents []WebhookEvent
	}{a.newBasePage("help", u, r), tokenRoutes, webhookEvents})
}

// --- Settings ---

func (a *Admin) handleSettings(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	// Someone with no panel here followed a link from before the Account page
	// split off. A browser keeps the #fragment over the redirect.
	if !a.hasSettings(r) {
		http.Redirect(w, r, "/portal/account", http.StatusFound)
		return
	}
	a.renderSettings(w, r, u, "", "")
}

func (a *Admin) renderSettings(w http.ResponseWriter, r *http.Request, u User, flash, errMsg string) {
	a.renderSettingsWith(w, r, u, flash, errMsg, nil)
}

// renderSettingsWith renders the settings page, letting the caller adjust the
// page data (the simulator adds its result) before it is drawn.
func (a *Admin) renderSettingsWith(w http.ResponseWriter, r *http.Request, u User, flash, errMsg string, adjust func(*SettingsPage)) {
	bp := a.newBasePage("settings", u, r)
	bp.Flash = flash
	bp.Error = errMsg
	users := a.state.Users()
	rows := make([]UserRow, 0, len(users))
	budget, canBudget := a.budgetViewer(r, bp.CSRFToken), a.canDo(r, "budget.manage")
	for _, usr := range users {
		rows = append(rows, UserRow{User: usr, IsSelf: usr.Username == u.Username, Roles: a.globalRoles(usr.Username),
			Attrs: attrLines(a.state.UserAttrs(usr.Username)),
			Budget: budget(ownerBudgetView(usr.Username, usr.Username, "/portal/budgets/owner#tab-users", canBudget),
				ownerSubject(usr.Username), ownerSubject(usr.Username), usr.Username)})
	}
	pricing, err := a.state.ModelPricingAll()
	if err != nil {
		a.log.Error("admin: model pricing query", "error", err)
		pricing = map[string]ModelPricing{}
	}
	activeModels := a.hub.ActiveModels()
	sort.Strings(activeModels)
	usageModels, err := a.state.UsageModels()
	if err != nil {
		a.log.Error("admin: usage models query", "error", err)
	}
	actions := authz.Actions()
	sort.Strings(actions)
	page := SettingsPage{
		basePage:    bp,
		Users:       rows,
		Opt:         a.state.RequestOpts(),
		OptDefaults: types.DefaultOptimizationTuning(),
		Context:     a.contextReport(),
		PortalHost:  a.state.PortalHost(),
		Pricing:     modelPricingRows(pricing, activeModels, usageModels),
		Currency:    a.state.CostCurrency(),
		Auth:        a.authSettings(r, u),

		Roles:            a.roleOptions(),
		PermissionGroups: permissionGroups(),
		ModelRules:       a.modelRules(),

		Policies:       a.policyRows(),
		PolicyTemplate: policyTemplate,
		Actions:        actions,
		Denials:        a.state.RecentDenials(),
	}
	if a.canDo(r, "settings.manage") {
		page.NewWebhook, page.KeepsRequestLog = newWebhookForm(), a.RequestLogDays > 0
		if page.Webhooks, err = a.webhookRows(); err != nil {
			a.log.Error("admin: read webhooks", "error", err)
			page.Error = "The webhooks could not be read."
		}
	}
	if errMsg != "" {
		page.OpenForm = createForms[r.URL.Path]
		if r.PostFormValue("id") != "" && page.OpenForm == "webhook-new" {
			page.OpenForm = "" // it was a change to a webhook that exists
		}
	}
	if adjust != nil {
		adjust(&page)
	}
	a.render(w, "settings", page)
}

// createForms are the settings forms kept closed until their button is pressed,
// by where they post. The policy form is not one: it posts where each policy's
// own editor does, so the path does not say which was refused.
var createForms = map[string]string{
	"/portal/settings/users":        "user-new",
	"/portal/settings/roles":        "role-editor",
	"/portal/settings/model-access": "rule-new",
	"/portal/settings/webhooks":     "webhook-new",
}

// oauthConsoleHints point an admin at the page where each provider's OAuth app
// is registered. Both are stable product URLs, not deep links into a console
// that reorganises.
var oauthConsoleHints = map[string]string{
	providerGitHub: "github.com/settings/developers → OAuth Apps",
	providerGoogle: "console.cloud.google.com → APIs & Services → Credentials → OAuth client ID (Web application)",
	providerOIDC:   "your identity provider's console (Zitadel: Projects → your project → New application → Web)",
}

// authSettings assembles the settings page's sign-in section.
func (a *Admin) authSettings(r *http.Request, u User) AuthSettings {
	smtp := a.state.SMTP()
	// Re-read the user: the context copy predates any identity change made by
	// the request now rendering this page, so linking an account would
	// otherwise render as still unlinked.
	if fresh, ok := a.state.LookupUser(u.Username); ok {
		u = fresh
	}
	providers := make([]OAuthProviderSettings, 0, len(oauthProviderOrder))
	for _, key := range oauthProviderOrder {
		p, cfg, ready := a.providerReady(key)
		if p.key == "" {
			continue
		}
		ident := p.get(u)
		ps := OAuthProviderSettings{
			Key:         key,
			Name:        p.name,
			Enabled:     cfg.Enabled,
			ClientID:    cfg.ClientID,
			HasSecret:   cfg.ClientSecret != "",
			Configured:  ready,
			CallbackURL: a.OAuthCallbackURL(r, key),
			Scope:       p.scope,
			ConsoleHint: oauthConsoleHints[key],
			Linked:      ident.ID != "",
			Label:       ident.Label,
		}
		if key == providerOIDC {
			oc := a.state.OIDC()
			ps.OIDC = true
			ps.OIDCIssuer = oc.Issuer
			ps.OIDCName = oc.Name
			ps.OIDCAuthMethod = oc.AuthMethod
			ps.OIDCDiscovered = oc.Discovered()
			ps.OIDCScopes = oc.ExtraScopes
			ps.OIDCRolesClaim = oc.RolesClaim
			ps.OIDCProvision = oc.Provision
			ps.OIDCRoleMap = attrLines(oc.RoleMap)
			ps.OIDCGroups = oc.GroupsClaim
			ps.OIDCTeamMap = attrLines(oc.TeamMap)
			ps.OIDCAttrMap = attrLines(oc.AttrMap)
			ps.OIDCRevalidate = oc.RevalidateMinutes
			ps.OIDCMachineSubjects = strings.Join(oc.MachineSubjects, "\n")
			ps.OIDCMachineRole = oc.MachineRole
			ps.OIDCUnscoped = a.state.unscopedOIDCAccounts()
		}
		providers = append(providers, ps)
	}
	return AuthSettings{
		Providers: providers,

		SMTPEnabled:     smtp.Enabled,
		SMTPHost:        smtp.Host,
		SMTPPort:        smtp.Port,
		SMTPUsername:    smtp.Username,
		SMTPHasPassword: smtp.Password != "",
		SMTPFrom:        smtp.From,
		SMTPSecurity:    smtp.Security,
		SMTPConfigured:  smtp.Configured(),

		Email:         u.Email,
		EmailVerified: u.EmailVerified,
	}
}

// handleModelPricingUpdate upserts one model's token rates.
func (a *Admin) handleModelPricingUpdate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	model := strings.TrimSpace(r.FormValue("model"))
	if model == "" {
		a.renderSettings(w, r, u, "", "model is required")
		return
	}
	inPPM, err := ParseRatePerMtok(r.FormValue("input_rate"))
	if err != nil {
		atField(w, "input_rate")
		a.renderSettings(w, r, u, "", "input "+err.Error())
		return
	}
	outPPM, err := ParseRatePerMtok(r.FormValue("output_rate"))
	if err != nil {
		atField(w, "output_rate")
		a.renderSettings(w, r, u, "", "output "+err.Error())
		return
	}
	cachedPPM, err := parseCachedRate(r.FormValue("cached_rate"))
	if err != nil {
		atField(w, "cached_rate")
		a.renderSettings(w, r, u, "", "cached input "+err.Error())
		return
	}
	basis := validBasis(r.FormValue("basis"))
	err = a.state.SetModelPricing(model, inPPM, outPPM, basis)
	// A form without the field, such as an older script's, changes nothing.
	if err == nil && r.PostForm.Has("cached_rate") {
		err = a.state.SetCachedRate(model, cachedPPM)
	}
	if err != nil {
		a.renderSettings(w, r, u, "", "could not save pricing: "+err.Error())
		return
	}
	cachedNote := ""
	if cachedPPM != nil {
		cachedNote = fmt.Sprintf(" cached=%d", *cachedPPM)
	}
	a.audit(r, "pricing.set",
		fmt.Sprintf("%s in=%d out=%d%s %s", model, inPPM, outPPM, cachedNote, basis))
	a.renderSettings(w, r, u, "Pricing saved for "+model+".", "")
}

// handleModelPricingDelete returns a model to unpriced.
func (a *Admin) handleModelPricingDelete(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	model := strings.TrimSpace(r.FormValue("model"))
	if err := a.state.DeleteModelPricing(model); err != nil {
		a.renderSettings(w, r, u, "", "could not clear pricing: "+err.Error())
		return
	}
	a.audit(r, "pricing.delete", model)
	a.renderSettings(w, r, u, "Pricing cleared for "+model+".", "")
}

// handleCostCurrencyUpdate sets the display currency label.
func (a *Admin) handleCostCurrencyUpdate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.FormValue("currency")))
	if err := a.state.SetCostCurrency(code); err != nil {
		atField(w, "currency")
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	a.audit(r, "pricing.currency", code)
	a.renderSettings(w, r, u, "Currency updated.", "")
}

// ContextReport is what the context options would save, or do, on the requests
// this router has seen, as shares of their prompt tokens.
type ContextReport struct {
	Requests                  int64
	Cleared, Repeated, Spaces string
}

func (a *Admin) contextReport() ContextReport {
	if a.ContextSample == nil {
		return ContextReport{}
	}
	n, prompt, s := a.ContextSample()
	share := func(tokens int64) string {
		if p := formatPct(100 * float64(tokens) / float64(max(1, prompt))); p != "" {
			return p
		}
		return "0%"
	}
	return ContextReport{Requests: n, Cleared: share(s[0]), Repeated: share(s[1]), Spaces: share(s[2])}
}

// optFormKeys lists the request-optimization settings keys in the order they
// appear on the form. Each maps to a checkbox whose form field name is the key.
var optFormKeys = []string{
	"reqopt.coalesce",
	"reqopt.coalesce_normalize",
	"reqopt.prefix_affinity",
	"reqopt.prefix_wait",
	"reqopt.response_cache",
	"reqopt.clear_old_results",
	"reqopt.dedup_results",
	"reqopt.compact_json",
	"reqopt.clean_requests",
	"reqopt.clean_aggressive",
	"reqopt.clamp_params",
}

func (a *Admin) handleOptimizationUpdate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	numbers := map[string]string{}
	for key := range optNumbers {
		if r.PostForm.Has(key) {
			numbers[key] = r.PostForm.Get(key)
		}
	}
	if err := a.state.SetRequestOptNumbers(numbers); err != nil {
		atFieldOf(w, err)
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	if err := a.state.SetDropSystemLines(r.FormValue("drop_system_lines")); err != nil {
		atField(w, "drop_system_lines")
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	for _, key := range optFormKeys {
		enabled := r.FormValue(key) != ""
		if err := a.state.SetRequestOpt(key, enabled); err != nil {
			a.renderSettings(w, r, u, "", err.Error())
			return
		}
	}
	a.audit(r, "settings.optimization", "")
	a.log.Info("admin: request-optimization settings updated", "actor", u.Username)
	redirectOrRefresh(w, r, "/portal/settings#tab-optimization")
}

// hostPattern matches a bare hostname or IP with an optional port. It rejects a
// scheme, path, whitespace, or quotes, all of which would corrupt the URLs and
// downloadable YAML the host is interpolated into.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)

// normalizePortalHost cleans an admin-supplied host. An empty input is valid and
// means "clear the override" (revert to configured/auto-detected). A non-empty
// value has any scheme and trailing path stripped, then must be a plain
// host[:port]; otherwise an error is returned.
func normalizePortalHost(in string) (string, error) {
	h := strings.TrimSpace(in)
	if h == "" {
		return "", nil
	}
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	h = strings.TrimSuffix(h, "/")
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	if !hostPattern.MatchString(h) {
		return "", fmt.Errorf("invalid host %q: use a hostname or host:port, without scheme or path", in)
	}
	return h, nil
}

func (a *Admin) handleHostUpdate(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	host, err := normalizePortalHost(r.FormValue("host"))
	if err != nil {
		atField(w, "host")
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	if err := a.state.SetPortalHost(host); err != nil {
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	a.audit(r, "settings.host", host)
	if host == "" {
		a.renderSettings(w, r, u, "Public host cleared; it will be detected automatically.", "")
		return
	}
	a.renderSettings(w, r, u, fmt.Sprintf("Public host set to %q.", host), "")
}

func (a *Admin) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	current := r.FormValue("current")
	newPw := r.FormValue("new")
	confirm := r.FormValue("confirm")
	if newPw != confirm {
		atField(w, "confirm")
		a.renderAccount(w, r, u, "", "New passwords do not match.")
		return
	}
	// Re-fetch from store to get current hash (context copy may be stale after a prior change).
	fresh, ok := a.state.LookupUser(u.Username)
	if !ok {
		a.renderAccount(w, r, u, "", "Internal error.")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(fresh.PasswordHash), []byte(current)); err != nil {
		atField(w, "current")
		a.renderAccount(w, r, u, "", "Current password is incorrect.")
		return
	}
	if err := checkNewPassword(newPw); err != nil {
		atField(w, "new")
		a.renderAccount(w, r, u, "", err.Error())
		return
	}
	hash, err := HashPassword(newPw)
	if err != nil {
		a.renderAccount(w, r, u, "", "Internal error.")
		return
	}
	if err := a.state.UpdateUser(u.Username, func(user *User) { user.PasswordHash = hash }); err != nil {
		a.renderAccount(w, r, u, "", "Password not changed: "+err.Error())
		return
	}
	// Whoever knew the old password may hold a session; keep only this one.
	keep := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		keep = c.Value
	}
	_ = a.state.RevokeSessions(u.Username, keep)
	a.audit(r, "user.password_change", u.Username)
	a.renderAccount(w, r, u, "Password updated. Your other sessions have been signed out.", "")
}

func (a *Admin) handleAddUser(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	if username == "" || password == "" {
		if username == "" {
			atField(w, "username")
		} else {
			atField(w, "password")
		}
		a.renderSettings(w, r, u, "", "Username and password are required.")
		return
	}
	if _, exists := a.state.LookupUser(username); exists {
		atField(w, "username")
		a.renderSettings(w, r, u, "", fmt.Sprintf("Username %q already exists.", username))
		return
	}
	if err := checkNewPassword(password); err != nil {
		atField(w, "password")
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	hash, err := HashPassword(password)
	if err != nil {
		a.renderSettings(w, r, u, "", "Internal error.")
		return
	}
	if err := a.state.AddUser(User{Username: username, PasswordHash: hash, Role: "member"}); err != nil {
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	a.audit(r, "user.add", username)
	a.renderSettings(w, r, u, fmt.Sprintf("User %q created.", username), "")
}

func (a *Admin) handleUserDisable(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	target := r.FormValue("username")
	if msg := a.userChangeRefused(r, target); msg != "" {
		a.renderSettings(w, r, u, "", msg)
		return
	}
	if target == u.Username {
		a.renderSettings(w, r, u, "", "Cannot disable yourself.")
		return
	}
	defer a.state.keepAnAdmin()()
	if a.state.isPrivileged(target) && a.state.otherActivePrivileged(target) == 0 {
		a.renderSettings(w, r, u, "", "Cannot disable the last admin account.")
		return
	}
	// Recorded as an admin's disable even if the provider had already
	// disabled the account, so its next sign-in does not undo this.
	if err := a.state.SetDisabledBy(target, true, ""); err != nil {
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	// Their tokens stop authenticating from here, but a client already
	// connected would otherwise keep serving until it next reconnects.
	for _, t := range a.state.ClientTokensFor(target, false) {
		a.hub.CloseByToken(t.TokenHash)
	}
	a.audit(r, "user.disable", target)
	redirectOrRefresh(w, r, "/portal/settings#tab-users")
}

func (a *Admin) handleUserEnable(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	target := r.FormValue("username")
	if msg := a.userChangeRefused(r, target); msg != "" {
		a.renderSettings(w, r, u, "", msg)
		return
	}
	if err := a.state.UpdateUser(target, func(user *User) { user.Disabled = false }); err != nil {
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	a.audit(r, "user.enable", target)
	redirectOrRefresh(w, r, "/portal/settings#tab-users")
}

func (a *Admin) handleUserResetPassword(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	target := r.FormValue("username")
	if msg := a.userChangeRefused(r, target); msg != "" {
		a.renderSettings(w, r, u, "", msg)
		return
	}
	if target == u.Username {
		a.renderSettings(w, r, u, "", "Change your own password on your account page.")
		return
	}
	if _, ok := a.state.LookupUser(target); !ok {
		a.renderSettings(w, r, u, "", fmt.Sprintf("User %q not found.", target))
		return
	}
	temp, err := generateTempPassword()
	if err != nil {
		a.renderSettings(w, r, u, "", "Internal error.")
		return
	}
	hash, err := HashPassword(temp)
	if err != nil {
		a.renderSettings(w, r, u, "", "Internal error.")
		return
	}
	// A password on a provider-managed account would be a way around the
	// provider, so setting one hands the account back to this router: its role
	// stops following the provider and every sign-in method works again. It
	// is the recovery path for when the provider is gone or misconfigured.
	target0, _ := a.state.LookupUser(target)
	released := target0.ManagedBy != ""
	if err := a.state.UpdateUser(target, func(user *User) {
		user.PasswordHash = hash
		user.ManagedBy = ""
	}); err != nil {
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	_ = a.state.RevokeSessions(target, "")
	a.audit(r, "user.password_reset", target)
	msg := fmt.Sprintf("Temporary password for %q: %s — copy it now, it will not be shown again. The user should change it after signing in.", target, temp)
	if released {
		a.audit(r, "user.release_managed", target)
		msg += " The account is no longer managed by single sign-on."
	}
	a.renderSettings(w, r, u, msg, "")
}

// roleManagedElsewhere returns why target's role may not be changed here, or
// "" if it may. A managed account's role follows its provider, and a change
// made here would silently revert at the user's next sign-in.
func (a *Admin) roleManagedElsewhere(target string) string {
	t, ok := a.state.LookupUser(target)
	if !ok || t.ManagedBy == "" {
		return ""
	}
	return fmt.Sprintf("%s's role is managed by single sign-on; change it at the identity provider.", target)
}

func (a *Admin) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	target := r.FormValue("username")
	if msg := a.userChangeRefused(r, target); msg != "" {
		a.renderSettings(w, r, u, "", msg)
		return
	}
	if err := a.state.DeleteUser(u.Username, target); err != nil {
		a.renderSettings(w, r, u, "", err.Error())
		return
	}
	a.audit(r, "user.delete", target)
	a.renderSettings(w, r, u, fmt.Sprintf("User %q deleted.", target), "")
}

// statsRows converts stats.Stats rows to StatRow slices sorted by total tokens desc.
func statsRows(s *stats.Stats) []StatRow {
	if s == nil {
		return nil
	}
	rows := s.ByModel()
	out := make([]StatRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, StatRow{
			Name:             r.Name,
			Requests:         r.Requests,
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		ti := out[i].PromptTokens + out[i].CompletionTokens
		tj := out[j].PromptTokens + out[j].CompletionTokens
		return ti > tj
	})
	return out
}

// --- API Key priority ---

func (a *Admin) handleAPIKeyPriority(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	keyHash := r.FormValue("key_hash")
	priority := r.FormValue("priority")
	if !a.canKeyLimits(r, keyHash) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := a.state.UpdateAPIKeyPriority(keyHash, priority); err != nil {
		http.Error(w, "could not update priority: "+err.Error(), http.StatusBadRequest)
		return
	}
	a.auditKeyChange(r, "api_key.priority", keyHash, priority)
	redirectOrRefresh(w, r, "/portal/api-keys")
}

// --- API Key max concurrent ---

func (a *Admin) handleAPIKeyMaxConcurrent(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	keyHash := r.FormValue("key_hash")
	limitStr := strings.TrimSpace(r.FormValue("max_concurrent"))
	if !a.canKeyLimits(r, keyHash) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var limit int
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 0 {
			http.Error(w, "max_concurrent must be a non-negative integer", http.StatusBadRequest)
			return
		}
		limit = n
	}
	if err := a.state.UpdateAPIKeyMaxConcurrent(keyHash, limit); err != nil {
		http.Error(w, "could not update max_concurrent: "+err.Error(), http.StatusBadRequest)
		return
	}
	a.auditKeyChange(r, "api_key.max_concurrent", keyHash, strconv.Itoa(limit))
	redirectOrRefresh(w, r, "/portal/api-keys")
}

func (a *Admin) auditKeyChange(r *http.Request, action, keyHash, value string) {
	k, _ := a.state.LookupAPIKeyByHash(keyHash)
	a.audit(r, action, k.Owner+"/"+k.Label+"="+value)
}

// buildClientGroups groups ClientTokenRows by owner, sorted: live users first, then alpha.
func buildClientGroups(rows []ClientTokenRow) []ClientUserGroup {
	groupMap := make(map[string]*ClientUserGroup)
	var order []string
	for _, row := range rows {
		if _, exists := groupMap[row.Owner]; !exists {
			groupMap[row.Owner] = &ClientUserGroup{Username: row.Owner}
			order = append(order, row.Owner)
		}
		g := groupMap[row.Owner]
		g.Tokens = append(g.Tokens, row)
		if row.Status == "connected" {
			g.HasLive = true
		}
	}
	groups := make([]ClientUserGroup, 0, len(groupMap))
	for _, username := range order {
		groups = append(groups, *groupMap[username])
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].HasLive != groups[j].HasLive {
			return groups[i].HasLive
		}
		return groups[i].Username < groups[j].Username
	})
	return groups
}

// --- Job / Queue cancel ---

func (a *Admin) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	reqID := r.FormValue("request_id")
	rec, ok := a.hub.LookupInFlightJob(reqID)
	if ok {
		// rec.ClientToken holds the token hash (the hub never sees plaintext).
		if _, cancel := a.jobAccess(r, rec.Req.ID, rec.Req.Owner, rec.ClientOwner); !cancel {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		a.hub.CancelRequest(reqID)
		a.audit(r, "job.cancel",
			"owner="+rec.Req.Owner+" model="+rec.Req.Model+" request="+reqID)
	}
	redirectOrRefresh(w, r, "/portal/clients")
}

func (a *Admin) handleQueueCancel(w http.ResponseWriter, r *http.Request) {
	// The route requires queue.cancel.
	if a.queue != nil {
		// nil means it was dispatched, finished, or cancelled already.
		if req := a.queue.PopByID(r.FormValue("request_id")); req != nil {
			// Its caller is still waiting, and identical requests may have
			// joined it; end them now rather than at the first-token timeout.
			if a.failRequest != nil {
				a.failRequest(req.ID, "request cancelled by an administrator")
			}
			a.audit(r, "queue.cancel",
				"owner="+req.Owner+" model="+req.Model+" request="+req.ID)
		}
	}
	redirectOrRefresh(w, r, "/portal/")
}

// priorityName converts a types.Priority value to its display string.
func priorityName(p int) string {
	switch p {
	case 0:
		return "high"
	case 2:
		return "low"
	default:
		return "normal"
	}
}

// humanTime formats a time as a human-readable relative string.
func humanTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("2006-01-02")
	}
}

// canKeyLimits reports whether the user may change a key's priority or
// concurrency limit.
func (a *Admin) canKeyLimits(r *http.Request, keyHash string) bool {
	k, ok := a.state.LookupAPIKeyByHash(keyHash)
	if !ok {
		return false
	}
	return a.can(r, "key.limits", ownedResource("key", k.KeyHash, k.Owner))
}

func attrLines(attrs map[string]string) string {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + attrs[k] + "\n")
	}
	return b.String()
}
