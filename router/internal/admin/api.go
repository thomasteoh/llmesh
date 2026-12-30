package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type statRowJSON struct {
	Name             string `json:"name"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
}

type dashboardJSON struct {
	// The counts cover what the caller may see. TotalRequests is router-wide,
	// and 0 for a caller who may not see everyone's usage.
	TotalRequests int64 `json:"total_requests"`
	ActiveClients int   `json:"active_clients"`
	APIKeyCount   int   `json:"api_key_count"`
	TokenCount    int   `json:"token_count"`
	QueueCount    int   `json:"queue_count"`
	// The refreshed regions, each rendered through the page's own
	// templates, so the script swaps in markup it did not have to know how to
	// build. The alias badges carry admin forms and CSRF tokens, which belong to
	// the server; the client rows carry status-badge classes and fallbacks that
	// were previously spelled out a second time in JavaScript.
	//
	// active_models_html and alias_chains_html replace an active_models list and
	// an active_aliases map that were sent on every poll and read by nothing,
	// leaving both cards frozen at whatever was true when the page loaded. The
	// map was also keyed the wrong way round for the card it would have fed:
	// alias→models, where the card needs model→aliases.
	ClientRowsHTML   string        `json:"client_rows_html"`
	ActiveModelsHTML string        `json:"active_models_html"`
	QueueRowsHTML    string        `json:"queue_rows_html"`
	AliasChainsHTML  string        `json:"alias_chains_html"`
	StatsByModel     []statRowJSON `json:"stats_by_model,omitempty"`
}

func toStatRowJSON(rows []StatRow) []statRowJSON {
	if len(rows) == 0 {
		return nil
	}
	out := make([]statRowJSON, len(rows))
	for i, r := range rows {
		out[i] = statRowJSON{
			Name:             r.Name,
			Requests:         r.Requests,
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
		}
	}
	return out
}

// ─── Logs API ─────────────────────────────────────────────────────────────────

type logEntryJSON struct {
	Time    string            `json:"time"`
	Level   string            `json:"level"`
	Message string            `json:"msg"`
	Attrs   map[string]string `json:"attrs,omitempty"`
}

type logsResponseJSON struct {
	Category string         `json:"category"`
	Entries  []logEntryJSON `json:"entries"`
}

func (a *Admin) handleLogsJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	category := r.URL.Query().Get("category")
	valid := false
	for _, c := range a.sink.Categories() {
		if c == category {
			valid = true
			break
		}
	}
	if !valid {
		http.Error(w, "invalid category", http.StatusBadRequest)
		return
	}
	limit := 200
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if n, err := strconv.Atoi(ls); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	entries := a.sink.Query(category, limit)
	out := make([]logEntryJSON, len(entries))
	for i, e := range entries {
		out[i] = logEntryJSON{
			Time:    e.Time.Format("2006-01-02T15:04:05.000Z07:00"),
			Level:   e.Level,
			Message: e.Message,
			Attrs:   e.Attrs,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(logsResponseJSON{Category: category, Entries: out})
}

// ─── Dashboard API ────────────────────────────────────────────────────────────

func (a *Admin) handleDashboardJSON(w http.ResponseWriter, r *http.Request) {
	models := a.dashboardModels(r)

	// The cards carry admin controls, so they are rendered with the caller's own
	// role and CSRF token — never a cached copy built for someone else.
	var csrf string
	if c, err := r.Cookie(sessionCookie); err == nil {
		if token, ok := a.sessions.getCSRF(c.Value); ok {
			csrf = token
		}
	}
	frag := dashboardFragmentData{
		// Built by the same functions the page uses, so a row the poll swaps in
		// describes the fleet exactly as a rendered one does.
		Clients:          a.dashboardClientRows(r),
		Models:           models.Models,
		QueueItems:       a.queueRows(r),
		AliasChains:      models.AliasChains,
		CanManageAliases: a.canDo(r, "alias.manage"),
		CSRFToken:        csrf,
	}
	counts := a.countsFor(r, frag.Clients)

	resp := dashboardJSON{
		TotalRequests:    counts.TotalRequests,
		ActiveClients:    counts.ActiveClients,
		APIKeyCount:      counts.APIKeyCount,
		TokenCount:       len(frag.Clients),
		QueueCount:       len(frag.QueueItems),
		ClientRowsHTML:   a.renderFragment("dashboard", "client-rows", frag),
		ActiveModelsHTML: a.renderFragment("dashboard", "active-models-list", frag),
		QueueRowsHTML:    a.renderFragment("dashboard", "queue-rows", frag),
		AliasChainsHTML:  a.renderFragment("aliases", "alias-chain-list", frag),
	}
	if counts.SeesAllUsage {
		resp.StatsByModel = toStatRowJSON(statsRows(a.stats))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// dashboardFragmentData is what the refreshed templates of the Dashboard and
// the Aliases page read, so the poll can render them without a whole page.
type dashboardFragmentData struct {
	Clients          []ClientRow
	Models           []ModelViewRow
	QueueItems       []QueuedJobRow
	AliasChains      []AliasChainRow
	CanManageAliases bool
	CSRFToken        string
}

// renderFragment renders one of a page's named list templates.
// Returns "" if rendering fails, which the page treats as "leave what is on
// screen alone" rather than blanking a card.
func (a *Admin) renderFragment(page, name string, data dashboardFragmentData) string {
	t := a.tmpls[page]
	if t == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		return ""
	}
	return buf.String()
}

// ─── Jobs API ─────────────────────────────────────────────────────────────────

type jobStatJSON struct {
	ID              string `json:"id"`
	Phase           string `json:"phase"`                    // "processing" | "generating"
	DeltaCount      int64  `json:"delta_count"`              // tokens generated so far
	TTFTMs          int64  `json:"ttft_ms,omitempty"`        // time-to-first-token in ms
	FirstChunkAtISO string `json:"first_chunk_at,omitempty"` // RFC3339
	// Conn is the connection serving this job, matching the data-conn-jobs
	// attribute on the container it belongs in. The connection's ID, not its
	// name: names repeat across owners, and a job inserted under a same-named
	// machine belonging to someone else is worse than one that fails to appear.
	Conn string `json:"conn"`
	// HTML is the job rendered through the same template the page used, so a job
	// that starts after the page loaded is inserted rather than reconstructed.
	// Only sent for a job the page does not already show.
	HTML string `json:"html,omitempty"`
}

// connCapacityJSON is one connection's live slot usage.
type connCapacityJSON struct {
	Conn          string `json:"conn"`
	InFlight      int    `json:"in_flight"`
	MaxConcurrent int    `json:"max_concurrent"`
}

// jobsJSON is the Clients page's live payload: what is running, and how loaded
// each connection is.
type jobsJSON struct {
	Jobs        []jobStatJSON      `json:"jobs"`
	Connections []connCapacityJSON `json:"connections"`
}

// handleJobsJSON returns live stats for all in-flight jobs visible to the caller.
//
// The `known` query parameter lists the job IDs the page is already showing.
// Anything not in it is returned with its markup attached, so the page can add a
// job that started since it loaded; rendering every row every poll would be
// wasted work on the common case where nothing has changed.
func (a *Admin) handleJobsJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	known := make(map[string]bool)
	for _, id := range strings.Split(r.URL.Query().Get("known"), ",") {
		if id != "" {
			known[id] = true
		}
	}
	// Same session-scoped token the page was rendered with, so a cancel button on
	// an inserted row posts exactly like one the server rendered.
	var csrf string
	if c, err := r.Cookie(sessionCookie); err == nil {
		if token, ok := a.sessions.getCSRF(c.Value); ok {
			csrf = token
		}
	}
	out := jobsJSON{Jobs: []jobStatJSON{}, Connections: []connCapacityJSON{}}
	for _, rec := range a.hub.AllInFlightJobs() {
		view, cancel := a.jobAccess(r, rec.Req.ID, rec.Req.Owner, rec.ClientOwner)
		if !view {
			continue
		}
		row := buildInFlightJobRow(rec, csrf, cancel)
		stat := jobStatJSON{
			ID:              row.ID,
			Phase:           row.Phase,
			DeltaCount:      int64(row.DeltaCount),
			TTFTMs:          int64(row.TTFTMs),
			FirstChunkAtISO: row.FirstChunkAtISO,
			Conn:            rec.ClientID,
		}
		if !known[row.ID] {
			stat.HTML = a.renderJobRow(row)
		}
		out.Jobs = append(out.Jobs, stat)
	}

	for _, c := range a.hub.ConnectionsLoad() {
		if !a.can(r, "client.view", ownedResource("client", c.ID, c.Owner)) {
			continue
		}
		out.Connections = append(out.Connections, connCapacityJSON{
			Conn:          c.ID,
			InFlight:      c.InFlight,
			MaxConcurrent: c.MaxConcurrent,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}

// ─── Connections API ──────────────────────────────────────────────────────────

// tokenConnsJSON is one client token's live connection state.
type tokenConnsJSON struct {
	TokenHash   string `json:"token_hash"`
	StatusClass string `json:"status_class"`
	StatusLabel string `json:"status_label"`
	LastSeen    string `json:"last_seen"`
	// Conns holds the IDs currently connected, in display order. IDs rather
	// than names because the page uses this as the set of connections still
	// alive, and a name shared by two machines cannot say which one dropped.
	Conns []string `json:"conns"`
}

// newConnJSON is a connection the page is not showing yet, with its markup.
type newConnJSON struct {
	TokenHash string `json:"token_hash"`
	ID        string `json:"id"`
	HTML      string `json:"html"`
}

type connectionsJSON struct {
	Tokens []tokenConnsJSON `json:"tokens"`
	New    []newConnJSON    `json:"new"`
}

// handleConnectionsJSON reports which clients are connected, so the Clients page
// can show one arriving or dropping without being reloaded.
//
// Deliberately narrow: it reads the hub and the token list and nothing else. The
// page itself also renders each machine's 24-hour performance summary, which
// costs a query per client and describes a window far too long to be worth
// re-reading every few seconds, so none of that is here.
//
// `known` lists the connection IDs already on the page; markup is returned only
// for the rest. Keyed on ID because client token names are only unique within an
// owner, so a name-keyed set would suppress the markup for a second owner's
// same-named machine and leave it invisible until a manual reload.
func (a *Admin) handleConnectionsJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	known := make(map[string]bool)
	for _, n := range strings.Split(r.URL.Query().Get("known"), ",") {
		if n != "" {
			known[n] = true
		}
	}

	var csrf string
	if c, err := r.Cookie(sessionCookie); err == nil {
		if token, ok := a.sessions.getCSRF(c.Value); ok {
			csrf = token
		}
	}

	out := connectionsJSON{Tokens: []tokenConnsJSON{}, New: []newConnJSON{}}
	for _, t := range a.visibleClientTokens(r) {
		infos := a.hub.ConnectedClientsByToken(t.TokenHash)
		ls := a.hub.LastSeenTime(t.TokenHash)
		_, class, label := clientStatusBadge(len(infos), !ls.IsZero())
		tc := tokenConnsJSON{
			TokenHash:   t.TokenHash,
			StatusClass: class,
			StatusLabel: label,
			Conns:       []string{},
		}
		if len(infos) == 0 && !ls.IsZero() {
			tc.LastSeen = humanTime(ls)
		}
		for _, ci := range infos {
			tc.Conns = append(tc.Conns, ci.ID)
			if !known[ci.ID] {
				if html := a.renderConnRow(a.buildConnRow(r, ci, t, csrf)); html != "" {
					out.New = append(out.New, newConnJSON{
						TokenHash: t.TokenHash,
						ID:        ci.ID,
						HTML:      html,
					})
				}
			}
		}
		out.Tokens = append(out.Tokens, tc)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}

// renderConnRow renders one connection through the Clients page's conn-row
// template. Returns "" if rendering fails, which the page treats as nothing to
// insert rather than showing a broken row.
func (a *Admin) renderConnRow(row ConnectedClientRow) string {
	t := a.tmpls["clients"]
	if t == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "conn-row", row); err != nil {
		return ""
	}
	return buf.String()
}

// renderJobRow renders one job through the Clients page's job-row template.
// Returns "" if rendering fails, which the page treats as "nothing to insert"
// rather than showing a broken row.
func (a *Admin) renderJobRow(row InFlightJobRow) string {
	t := a.tmpls["clients"]
	if t == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "job-row", row); err != nil {
		return ""
	}
	return buf.String()
}

// ─── Usage API ────────────────────────────────────────────────────────────────

type usageSeriesJSON struct {
	Name             string  `json:"name"`
	Requests         []int64 `json:"requests"`
	PromptTokens     []int64 `json:"prompt_tokens"`
	CompletionTokens []int64 `json:"completion_tokens"`
	// Cost is charged plus estimated per bucket, in micro-units, for charting.
	// The split is not per-bucket: a stacked chart of one series cannot show two
	// bases at once, and the split that matters is reported in the totals.
	CostMicro          []int64 `json:"cost_micro"`
	TotalRequests      int64   `json:"total_requests"`
	TotalTokens        int64   `json:"total_tokens"`
	ActualCostMicro    int64   `json:"actual_cost_micro"`
	EstimatedCostMicro int64   `json:"estimated_cost_micro"`
}

type usageResponseJSON struct {
	Range   string            `json:"range"`
	Group   string            `json:"group"`
	Step    string            `json:"step,omitempty"`
	StepMS  int64             `json:"step_ms,omitempty"`
	Buckets []string          `json:"buckets"`
	Series  []usageSeriesJSON `json:"series"`
	// Currency is a display label; llmesh does no conversion.
	Currency string `json:"currency"`
	Totals   struct {
		Requests         int64 `json:"requests"`
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		// CachedPromptTokens is the part of PromptTokens served from a prompt cache.
		CachedPromptTokens int64 `json:"cached_prompt_tokens"`
		// Charged and estimated stay separate so the portal can never present a
		// modelled figure as money actually spent.
		ActualCostMicro    int64 `json:"actual_cost_micro"`
		EstimatedCostMicro int64 `json:"estimated_cost_micro"`
		// UnpricedRequests is how many requests contributed no cost because their
		// model has no rate. Without it a total looks complete when it is not.
		UnpricedRequests int64 `json:"unpriced_requests"`
	} `json:"totals"`
}

// usageWindow converts a range name into a dense bucket grid.
func usageWindow(rng string, now time.Time) (since, until time.Time, buckets []string, daily bool, ok bool) {
	now = now.UTC()
	switch rng {
	case "24h", "7d":
		hours := 24
		if rng == "7d" {
			hours = 7 * 24
		}
		until = now.Truncate(time.Hour).Add(time.Hour)
		since = until.Add(-time.Duration(hours) * time.Hour)
		for t := since; t.Before(until); t = t.Add(time.Hour) {
			buckets = append(buckets, t.Format(time.RFC3339))
		}
		return since, until, buckets, false, true
	case "30d", "90d":
		days := 30
		if rng == "90d" {
			days = 90
		}
		until = now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		since = until.AddDate(0, 0, -days)
		for t := since; t.Before(until); t = t.AddDate(0, 0, 1) {
			buckets = append(buckets, t.Format("2006-01-02"))
		}
		return since, until, buckets, true, true
	}
	return time.Time{}, time.Time{}, nil, false, false
}

// usageSteps are the steps offered for each range, the default first.
var usageSteps = map[string][]string{
	"24h": {"1h", "3h", "6h"},
	"7d":  {"6h", "1h", "1d"},
	"30d": {"1d", "7d"},
	"90d": {"7d", "1d"},
}

// chartWindow is a period and the parts it is divided into.
type chartWindow struct {
	since, until time.Time
	buckets      []string // when each part begins
	step         string   // empty if the caller did not ask for one
	stepMS       int64
	daily        bool
	index        func(bucket string) (int, bool)
}

// readUsageWindow reads step and tz. Without a step the parts are what they
// were before there was a choice, hours or UTC days by the range.
func readUsageWindow(r *http.Request, rng string, now time.Time) (w chartWindow, ok bool) {
	w.since, w.until, w.buckets, w.daily, ok = usageWindow(rng, now)
	if !ok {
		return w, false
	}
	step, okStep := readStep(r, usageSteps[rng])
	offset, okTZ := readOffset(r)
	if !okStep || !okTZ {
		return w, false
	}
	if r.URL.Query().Get("step") == "" {
		at := make(map[string]int, len(w.buckets))
		for i, b := range w.buckets {
			at[b] = i
		}
		w.index = func(b string) (int, bool) { i, ok := at[b]; return i, ok }
		return w, true
	}
	if step.Name == "" {
		step = binSteps[usageSteps[rng][0]]
	}
	// Up to now by the hour, which is how usage is stored.
	length := w.until.Sub(w.since)
	w.until = now.UTC().Truncate(time.Hour).Add(time.Hour)
	grid := newBins(w.until.Add(-length), w.until, step.Length, offset)
	// Whole parts, so that a first one does not look low.
	w.since, w.daily, w.step, w.stepMS = grid.start, false, step.Name, step.Length.Milliseconds()
	w.buckets = make([]string, grid.n)
	for i := range w.buckets {
		w.buckets[i] = grid.at(i).Format(time.RFC3339)
	}
	w.index = func(b string) (int, bool) {
		at, err := time.Parse(time.RFC3339, b)
		if err != nil {
			return 0, false
		}
		return grid.index(at)
	}
	return w, true
}

// maxUsageSeries caps how many named series are returned; the remainder is
// folded into an "other" series so charts stay readable.
const maxUsageSeries = 8

// handleUsageJSON returns time-series usage for the dashboard. Members see
// only their own usage; admins see everything.
func (a *Admin) handleUsageJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = "7d"
	}
	group := r.URL.Query().Get("group")
	if group == "" {
		group = "model"
	}
	groupBy := group
	if group == "user" {
		groupBy = "owner"
	}
	win, ok := readUsageWindow(r, rng, time.Now())
	if !ok {
		http.Error(w, "invalid range, step or tz", http.StatusBadRequest)
		return
	}
	since, until, buckets, daily := win.since, win.until, win.buckets, win.daily
	rows, err := a.state.QueryUsage(since, until, groupBy, daily, a.ownerScope(r, "usage.view"))
	if err != nil {
		a.log.Error("admin: usage query", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	seriesMap := make(map[string]*usageSeriesJSON)
	var order []string
	resp := usageResponseJSON{Range: rng, Group: group, Step: win.step, StepMS: win.stepMS, Buckets: buckets, Currency: a.state.CostCurrency()}
	for _, row := range rows {
		i, ok := win.index(row.Bucket)
		if !ok {
			continue
		}
		s, ok := seriesMap[row.Name]
		if !ok {
			s = &usageSeriesJSON{
				Name:             row.Name,
				Requests:         make([]int64, len(buckets)),
				PromptTokens:     make([]int64, len(buckets)),
				CompletionTokens: make([]int64, len(buckets)),
				CostMicro:        make([]int64, len(buckets)),
			}
			seriesMap[row.Name] = s
			order = append(order, row.Name)
		}
		s.Requests[i] += row.Requests
		s.PromptTokens[i] += row.PromptTokens
		s.CompletionTokens[i] += row.CompletionTokens
		s.CostMicro[i] += row.TotalCostMicro()
		s.TotalRequests += row.Requests
		s.TotalTokens += row.PromptTokens + row.CompletionTokens
		s.ActualCostMicro += row.ActualCostMicro
		s.EstimatedCostMicro += row.EstimatedCostMicro
		resp.Totals.Requests += row.Requests
		resp.Totals.PromptTokens += row.PromptTokens
		resp.Totals.CompletionTokens += row.CompletionTokens
		resp.Totals.CachedPromptTokens += row.CachedPromptTokens
		resp.Totals.ActualCostMicro += row.ActualCostMicro
		resp.Totals.EstimatedCostMicro += row.EstimatedCostMicro
		resp.Totals.UnpricedRequests += row.UnpricedRequests
	}

	all := make([]usageSeriesJSON, 0, len(order))
	for _, name := range order {
		all = append(all, *seriesMap[name])
	}
	sort.Slice(all, func(i, j int) bool { return all[i].TotalTokens > all[j].TotalTokens })
	if len(all) > maxUsageSeries {
		other := usageSeriesJSON{
			Name:             "other",
			Requests:         make([]int64, len(buckets)),
			PromptTokens:     make([]int64, len(buckets)),
			CompletionTokens: make([]int64, len(buckets)),
			CostMicro:        make([]int64, len(buckets)),
		}
		for _, s := range all[maxUsageSeries:] {
			for i := range buckets {
				other.Requests[i] += s.Requests[i]
				other.PromptTokens[i] += s.PromptTokens[i]
				other.CompletionTokens[i] += s.CompletionTokens[i]
				other.CostMicro[i] += s.CostMicro[i]
			}
			other.TotalRequests += s.TotalRequests
			other.TotalTokens += s.TotalTokens
			other.ActualCostMicro += s.ActualCostMicro
			other.EstimatedCostMicro += s.EstimatedCostMicro
		}
		all = append(all[:maxUsageSeries], other)
	}
	resp.Series = all
	if resp.Series == nil {
		resp.Series = []usageSeriesJSON{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(resp)
}

// ─── Performance API ──────────────────────────────────────────────────────────

// perfMetric describes one selectable performance series: how to pull a value out
// of a bucket's counters, and how the portal should label it.
type perfMetric struct {
	Unit string
	// value extracts the plotted number from one bucket's counters, returning
	// false when that bucket holds no measurement for this metric. Distinguishing
	// "no data" from zero matters for rates: plotting a gap as 0 tok/s would draw
	// a dip that never happened.
	value func(PerfStats) (float64, bool)
}

var perfMetrics = map[string]perfMetric{
	"gen_tps": {
		Unit: "tok/s",
		value: func(p PerfStats) (float64, bool) {
			v := p.GenTokensPerSec()
			return v, v > 0
		},
	},
	"prompt_tps": {
		Unit: "tok/s",
		value: func(p PerfStats) (float64, bool) {
			v := p.PromptTokensPerSec()
			return v, v > 0
		},
	},
	"ttft": {
		Unit: "ms",
		value: func(p PerfStats) (float64, bool) {
			return p.AvgTTFTMS(), p.TTFTSamples > 0
		},
	},
	"queue": {
		Unit: "ms",
		value: func(p PerfStats) (float64, bool) {
			return p.AvgQueueMS(), p.Samples > 0
		},
	},
	"total": {
		Unit: "ms",
		value: func(p PerfStats) (float64, bool) {
			return p.AvgTotalMS(), p.Samples > 0
		},
	},
}

type perfSeriesJSON struct {
	Name string `json:"name"`
	// Values is one entry per bucket, nil where that bucket has no measurement so
	// the chart can break the line instead of drawing a false zero.
	Values  []*float64 `json:"values"`
	Average float64    `json:"average"`
	Samples int64      `json:"samples"`
}

// perfTotalsJSON is the summary row shown as tiles above the chart. Averages are
// weighted across every request in the window, not across buckets.
type perfTotalsJSON struct {
	Samples             int64   `json:"samples"`
	AvgTTFTMS           float64 `json:"avg_ttft_ms"`
	MaxTTFTMS           float64 `json:"max_ttft_ms"`
	AvgQueueMS          float64 `json:"avg_queue_ms"`
	MaxQueueMS          float64 `json:"max_queue_ms"`
	AvgTotalMS          float64 `json:"avg_total_ms"`
	MaxTotalMS          float64 `json:"max_total_ms"`
	GenTokensPerSec     float64 `json:"gen_tokens_per_sec"`
	PromptTokensPerSec  float64 `json:"prompt_tokens_per_sec"`
	BackendMeasuredFrac float64 `json:"backend_measured_frac"`
}

type perfResponseJSON struct {
	Range   string           `json:"range"`
	Group   string           `json:"group"`
	Metric  string           `json:"metric"`
	Unit    string           `json:"unit"`
	Step    string           `json:"step,omitempty"`
	StepMS  int64            `json:"step_ms,omitempty"`
	Buckets []string         `json:"buckets"`
	Series  []perfSeriesJSON `json:"series"`
	Totals  perfTotalsJSON   `json:"totals"`
}

// maxPerfSeries caps how many named series the chart receives. Unlike token
// counts, rates cannot be meaningfully folded into an "other" bucket — averaging
// unrelated models' speeds produces a number that describes nothing — so the
// tail is dropped and the response says how many were left out.
const maxPerfSeries = 8

// handlePerfJSON returns time-series inference performance for the dashboard
// chart. Members see only their own requests; admins see everything.
func (a *Admin) handlePerfJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = "7d"
	}
	group := r.URL.Query().Get("group")
	if group == "" {
		group = "model"
	}
	metricName := r.URL.Query().Get("metric")
	if metricName == "" {
		metricName = "gen_tps"
	}
	metric, ok := perfMetrics[metricName]
	if !ok {
		http.Error(w, "invalid metric", http.StatusBadRequest)
		return
	}
	// Grouping by client names other people's machines ("owner/name"). The owner
	// filter below keeps a member's rows to their own requests, but those requests
	// may have been served by anyone's hardware, so the series names would still
	// disclose the fleet — which the Clients page deliberately does not show a
	// member. Admin-only, matching that page's scoping.
	if group == "client" && !a.canDo(r, "fleet.view") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// The chart's grouping control is shared with the usage chart, which calls the
	// owner dimension "user"; the perf table stores it as "owner".
	groupBy := group
	if group == "user" {
		groupBy = "owner"
	}
	win, ok := readUsageWindow(r, rng, time.Now())
	if !ok {
		http.Error(w, "invalid range, step or tz", http.StatusBadRequest)
		return
	}
	since, until, buckets, daily := win.since, win.until, win.buckets, win.daily
	ownerFilter := a.ownerScope(r, "usage.view")
	rows, err := a.state.QueryPerf(since, until, groupBy, daily, ownerFilter)
	if err != nil {
		a.log.Error("admin: perf query", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	totals, err := a.state.PerfTotals(since, until, ownerFilter)
	if err != nil {
		a.log.Error("admin: perf totals", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Accumulate raw counters per (series, bucket) first. Rates have to be derived
	// from summed tokens and summed time, so they cannot be averaged after the
	// fact — a bucket's value is only correct once all its rows are folded in.
	cells := make(map[string][]PerfStats)
	agg := make(map[string]*PerfStats)
	var order []string
	for _, row := range rows {
		i, ok := win.index(row.Bucket)
		if !ok {
			continue
		}
		if _, seen := cells[row.Name]; !seen {
			cells[row.Name] = make([]PerfStats, len(buckets))
			agg[row.Name] = &PerfStats{}
			order = append(order, row.Name)
		}
		cells[row.Name][i].Add(row.PerfStats)
		agg[row.Name].Add(row.PerfStats)
	}

	all := make([]perfSeriesJSON, 0, len(order))
	for _, name := range order {
		s := perfSeriesJSON{
			Name:    name,
			Values:  make([]*float64, len(buckets)),
			Samples: agg[name].Samples,
		}
		for i, c := range cells[name] {
			if v, ok := metric.value(c); ok {
				s.Values[i] = &v
			}
		}
		if v, ok := metric.value(*agg[name]); ok {
			s.Average = v
		}
		all = append(all, s)
	}
	// Busiest series first, so truncation drops the least-used ones. Ties break on
	// name: the chart assigns colours by position, so a non-deterministic order
	// would reshuffle the legend between polls.
	sort.Slice(all, func(i, j int) bool {
		if all[i].Samples != all[j].Samples {
			return all[i].Samples > all[j].Samples
		}
		return all[i].Name < all[j].Name
	})
	if len(all) > maxPerfSeries {
		a.log.Debug("admin: perf series truncated",
			"shown", maxPerfSeries, "dropped", len(all)-maxPerfSeries, "group", group)
		all = all[:maxPerfSeries]
	}

	resp := perfResponseJSON{
		Range:   rng,
		Group:   group,
		Metric:  metricName,
		Unit:    metric.Unit,
		Step:    win.step,
		StepMS:  win.stepMS,
		Buckets: buckets,
		Series:  all,
		Totals: perfTotalsJSON{
			Samples:             totals.Samples,
			AvgTTFTMS:           totals.AvgTTFTMS(),
			MaxTTFTMS:           totals.TTFTMSMax,
			AvgQueueMS:          totals.AvgQueueMS(),
			MaxQueueMS:          totals.QueueMSMax,
			AvgTotalMS:          totals.AvgTotalMS(),
			MaxTotalMS:          totals.TotalMSMax,
			GenTokensPerSec:     totals.GenTokensPerSec(),
			PromptTokensPerSec:  totals.PromptTokensPerSec(),
			BackendMeasuredFrac: totals.BackendMeasuredFrac(),
		},
	}
	if resp.Series == nil {
		resp.Series = []perfSeriesJSON{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(resp)
}

func (a *Admin) handleAuditLogJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := 200
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if n, err := strconv.Atoi(ls); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	entries, err := a.state.GetAuditLog(limit)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []AuditEntry{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(entries)
}
