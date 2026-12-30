package admin

import (
	"encoding/csv"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"llmesh/pkg/types"
)

// perfRange is a period the Performance page offers, and the steps its charts
// can be divided into. Each step is a multiple of the first.
type perfRange struct {
	Name, Label string
	Length      time.Duration
	Steps       []string
}

var perfRanges = []perfRange{
	{"1h", "1 hour", time.Hour, []string{"1m", "5m", "15m"}},
	{"6h", "6 hours", 6 * time.Hour, []string{"5m", "15m", "30m", "1h"}},
	{"24h", "24 hours", day, []string{"15m", "1h", "3h", "6h"}},
	{"7d", "7 days", 7 * day, []string{"1h", "3h", "6h", "1d"}},
	{"30d", "30 days", 30 * day, []string{"6h", "1d", "7d"}},
}

// A speed over a handful of tokens is mostly timer noise.
const (
	minDecodeTokens  = 8
	minPrefillTokens = 50
)

// perfMeasures are what is plotted. Each takes a value from an attempt, false if
// it has none. For all but speeds, high is bad; tail picks the bad end.
var perfMeasures = []struct {
	Key   string
	Speed bool
	Value func(*types.Attempt) (float64, bool)
}{
	{"generation", true, func(a *types.Attempt) (float64, bool) {
		if a.DecodeTokens < minDecodeTokens || a.DecodeMS <= 0 {
			return 0, false
		}
		return float64(a.DecodeTokens) / a.DecodeMS * 1000, true
	}},
	{"prompt", true, func(a *types.Attempt) (float64, bool) {
		if a.PrefillTokens < minPrefillTokens || a.PrefillMS <= 0 {
			return 0, false
		}
		return float64(a.PrefillTokens) / a.PrefillMS * 1000, true
	}},
	{"ttft", false, func(a *types.Attempt) (float64, bool) { return a.TTFTMS, a.Outcome == types.OutcomeOK && a.TTFTMS > 0 }},
	// A retry's wait includes the attempts before it.
	{"queue", false, func(a *types.Attempt) (float64, bool) { return a.QueueMS, a.Number == 1 }},
	{"run", false, func(a *types.Attempt) (float64, bool) { return a.RunMS, a.Outcome == types.OutcomeOK }},
}

func failedOutcome(o string) bool { return o != types.OutcomeOK && o != types.OutcomeStopped }

// spread is the middle and the bad end of a set of values: for speeds the value
// that 95% beat, for times the one that 5% exceed. nil where nothing was
// measured, which is not the same as zero.
type spread struct {
	Median *float64 `json:"median"`
	Tail   *float64 `json:"tail"`
}

func spreadOf(vals []float64, speed bool) spread {
	n := len(vals)
	if n == 0 {
		return spread{}
	}
	sort.Float64s(vals)
	rank := func(p float64) *float64 {
		v := math.Round(vals[max(0, int(math.Ceil(p*float64(n)))-1)]*10) / 10
		return &v
	}
	if speed {
		return spread{rank(0.5), rank(0.05)}
	}
	return spread{rank(0.5), rank(0.95)}
}

// perfGroup collects attempts that are reported together.
type perfGroup struct {
	Requests, Failed, Stopped int
	prompt, cached            int64
	values                    [5][]float64 // by perfMeasures
}

// merge adds the attempts of another group.
func (g *perfGroup) merge(o *perfGroup) {
	g.Requests, g.Failed, g.Stopped = g.Requests+o.Requests, g.Failed+o.Failed, g.Stopped+o.Stopped
	g.prompt, g.cached = g.prompt+o.prompt, g.cached+o.cached
	for i := range g.values {
		g.values[i] = append(g.values[i], o.values[i]...)
	}
}

func (g *perfGroup) add(a *types.Attempt) {
	g.Requests++
	switch {
	case failedOutcome(a.Outcome):
		g.Failed++
	case a.Outcome == types.OutcomeStopped:
		g.Stopped++
	}
	g.prompt += int64(a.PromptTokens)
	g.cached += int64(a.CachedTokens)
	for i, m := range perfMeasures {
		if v, ok := m.Value(a); ok {
			g.values[i] = append(g.values[i], v)
		}
	}
}

// perfSummary is one row of a table: a group over the whole period.
type perfSummary struct {
	Name      string            `json:"name"`
	Attempts  int               `json:"attempts"`
	Failed    int               `json:"failed"`
	Stopped   int               `json:"stopped"`
	CachedPct *float64          `json:"cached_pct"`
	Measures  map[string]spread `json:"measures"`
}

func (g *perfGroup) summary(name string) perfSummary {
	s := perfSummary{Name: name, Attempts: g.Requests, Failed: g.Failed, Stopped: g.Stopped, Measures: map[string]spread{}}
	if g.prompt > 0 {
		v := math.Round(1000*float64(g.cached)/float64(g.prompt)) / 10
		s.CachedPct = &v
	}
	for i, m := range perfMeasures {
		s.Measures[m.Key] = spreadOf(g.values[i], m.Speed)
	}
	return s
}

// perfLine is one series, with a value for each point in time.
type perfLine struct {
	Name     string              `json:"name"`
	Attempts []int               `json:"attempts"`
	Failed   []int               `json:"failed"`
	Stopped  []int               `json:"stopped"`
	Measures map[string][]spread `json:"measures"`
}

type performanceJSON struct {
	Range string `json:"range"`
	// Since is when the first point begins, which is up to a step before the
	// period does.
	Since  int64    `json:"since"`
	Step   string   `json:"step"`
	StepMS int64    `json:"step_ms"`
	Steps  []string `json:"steps"` // to choose from
	Points int      `json:"points"`
	// LogStart is when the log begins, if that is inside the period.
	LogStart int64         `json:"log_start,omitempty"`
	KeepsLog bool          `json:"keeps_log"`
	Models   []string      `json:"models"`
	Clients  []string      `json:"clients"`
	Lines    []perfLine    `json:"lines"`
	Dropped  int           `json:"dropped"` // series left out of the charts
	Total    perfSummary   `json:"total"`
	ByModel  []perfSummary `json:"by_model"`
	ByClient []perfSummary `json:"by_client"`
	// BySize and ByLoad group by tokens to evaluate and by jobs at once.
	BySize      []perfSummary `json:"by_size"`
	ByLoad      []perfSummary `json:"by_load"`
	RouterTimed float64       `json:"router_timed"` // share of speeds the backend did not report
}

// Bands for the two things that most explain a slow request.
var (
	sizeBands = []struct {
		below int
		name  string
	}{{500, "Under 500"}, {2000, "500 to 2k"}, {8000, "2k to 8k"}, {32000, "8k to 32k"}, {math.MaxInt, "Over 32k"}}
	loadBands = []struct {
		below int
		name  string
	}{{2, "1"}, {3, "2"}, {5, "3 to 4"}, {9, "5 to 8"}, {math.MaxInt, "Over 8"}}
)

// readAttemptFilter reads the filters the two endpoints share. It answers the
// request itself, and returns false, if they are not acceptable.
func (a *Admin) readAttemptFilter(w http.ResponseWriter, r *http.Request) (f attemptFilter, rng perfRange, ok bool) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return f, rng, false
	}
	q := r.URL.Query()
	name := q.Get("range")
	if name == "" {
		name = "24h"
	}
	for _, p := range perfRanges {
		if p.Name == name {
			rng = p
		}
	}
	if rng.Name == "" {
		http.Error(w, "invalid range", http.StatusBadRequest)
		return f, rng, false
	}
	f.until = time.Now().UTC().Truncate(time.Second).Add(time.Second)
	f.since = f.until.Add(-rng.Length)
	f.model, f.client = q.Get("model"), q.Get("client")
	f.owners = a.ownerScope(r, "usage.view")
	// Client names say whose machines exist, which not everyone may know.
	if (f.client != "" || q.Get("split") == "client") && !a.canDo(r, "fleet.view") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return f, rng, false
	}
	return f, rng, true
}

func (a *Admin) handlePerformancePage(w http.ResponseWriter, r *http.Request) {
	a.render(w, "performance", struct {
		basePage
		Ranges      []perfRange
		SeesClients bool
	}{a.newBasePage("performance", ctxGetUser(r), r), perfRanges, a.canDo(r, "fleet.view")})
}

// handlePerformanceJSON serves the charts and tables of the Performance page.
func (a *Admin) handlePerformanceJSON(w http.ResponseWriter, r *http.Request) {
	f, rng, ok := a.readAttemptFilter(w, r)
	if !ok {
		return
	}
	split := r.URL.Query().Get("split")
	var lineOf func(*types.Attempt) string
	switch split {
	case "":
		lineOf = func(*types.Attempt) string { return "" }
	case "model":
		lineOf = func(at *types.Attempt) string { return at.Model }
	case "client":
		lineOf = func(at *types.Attempt) string { return at.Client }
	default:
		http.Error(w, "invalid split", http.StatusBadRequest)
		return
	}
	seesClients := a.canDo(r, "fleet.view")
	step, okStep := readStep(r, rng.Steps)
	offset, okTZ := readOffset(r)
	if !okStep || !okTZ {
		http.Error(w, "invalid step or tz", http.StatusBadRequest)
		return
	}
	auto := step.Name == ""
	if auto {
		step = binSteps[rng.Steps[0]] // to be widened once the attempts are known
	}
	grid := newBins(f.since, f.until, step.Length, offset)
	lines := map[string][]perfGroup{}
	total := &perfGroup{}
	byModel, byClient := map[string]*perfGroup{}, map[string]*perfGroup{}
	bySize, byLoad := make([]perfGroup, len(sizeBands)), make([]perfGroup, len(loadBands))
	into := func(m map[string]*perfGroup, name string, at *types.Attempt) {
		if m[name] == nil {
			m[name] = &perfGroup{}
		}
		m[name].add(at)
	}
	timed, byRouter := 0, 0
	err := a.state.eachAttempt(f, "recent", requestLogMaxRows, func(at *types.Attempt) error {
		name := lineOf(at)
		if lines[name] == nil {
			lines[name] = make([]perfGroup, grid.n)
		}
		if i, ok := grid.index(at.At); ok {
			lines[name][i].add(at)
		}
		total.add(at)
		into(byModel, at.Model, at)
		if seesClients {
			into(byClient, at.Client, at)
		}
		if at.Outcome == types.OutcomeOK && at.PromptTokens > 0 {
			evaluated := at.PromptTokens - at.CachedTokens
			for i, b := range sizeBands {
				if evaluated < b.below {
					bySize[i].add(at)
					break
				}
			}
		}
		for i, b := range loadBands {
			if at.Running < b.below {
				byLoad[i].add(at)
				break
			}
		}
		if at.DecodeMS > 0 || at.PrefillMS > 0 {
			timed++
			if !at.FromBackend {
				byRouter++
			}
		}
		return nil
	})
	if err != nil {
		a.log.Error("admin: request log query", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if auto {
		counts := make([]int, grid.n)
		for _, groups := range lines {
			for i := range groups {
				counts[i] += groups[i].Requests
			}
		}
		fine := grid
		step = autoStep(fine, counts, max(1, min(len(lines), maxPerfSeries)), f.since, f.until, offset, rng.Steps)
		grid = newBins(f.since, f.until, step.Length, offset)
		for name, groups := range lines {
			wide := make([]perfGroup, grid.n)
			for i := range groups {
				if j, ok := grid.index(fine.at(i)); ok && groups[i].Requests > 0 {
					wide[j].merge(&groups[i])
				}
			}
			lines[name] = wide
		}
	}
	points := grid.n

	out := performanceJSON{Range: rng.Name, Since: grid.start.UnixMilli(), Step: step.Name, StepMS: step.Length.Milliseconds(), Steps: rng.Steps, Points: points, KeepsLog: a.RequestLogDays > 0,
		Total: total.summary(""), ByModel: summaries(byModel), ByClient: summaries(byClient),
		BySize: []perfSummary{}, ByLoad: []perfSummary{}, Lines: []perfLine{}}
	for i, b := range sizeBands {
		if bySize[i].Requests > 0 {
			out.BySize = append(out.BySize, bySize[i].summary(b.name))
		}
	}
	for i, b := range loadBands {
		if byLoad[i].Requests > 0 {
			out.ByLoad = append(out.ByLoad, byLoad[i].summary(b.name))
		}
	}
	if timed > 0 {
		out.RouterTimed = float64(byRouter) / float64(timed)
	}

	// The busiest series are drawn, by name so that they stay in place.
	names := []string{""}
	if split != "" {
		busiest := out.ByModel
		if split == "client" {
			busiest = out.ByClient
		}
		out.Dropped = max(0, len(busiest)-maxPerfSeries)
		names = names[:0]
		for _, s := range busiest[:len(busiest)-out.Dropped] {
			names = append(names, s.Name)
		}
		sort.Strings(names)
	}
	for _, name := range names {
		groups := lines[name]
		if groups == nil {
			continue
		}
		l := perfLine{Name: name, Attempts: make([]int, points), Failed: make([]int, points), Stopped: make([]int, points), Measures: map[string][]spread{}}
		for i, m := range perfMeasures {
			vals := make([]spread, points)
			for p := range groups {
				vals[p] = spreadOf(groups[p].values[i], m.Speed)
			}
			l.Measures[m.Key] = vals
		}
		for p, g := range groups {
			l.Attempts[p], l.Failed[p], l.Stopped[p] = g.Requests, g.Failed, g.Stopped
		}
		out.Lines = append(out.Lines, l)
	}

	// What can be chosen is everything in the period, not only what is chosen.
	all := f
	all.model, all.client = "", ""
	out.Models, out.Clients, err = a.state.attemptNames(all)
	if err == nil {
		var oldest time.Time
		if oldest, err = a.state.oldestAttempt(); oldest.After(f.since) {
			out.LogStart = oldest.UnixMilli()
		}
	}
	if err != nil {
		a.log.Error("admin: request log query", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !seesClients {
		out.Clients = nil
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}

// summaries lists groups, the busiest first.
func summaries(groups map[string]*perfGroup) []perfSummary {
	out := make([]perfSummary, 0, len(groups))
	for name, g := range groups {
		out = append(out, g.summary(name))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Attempts != out[j].Attempts {
			return out[i].Attempts > out[j].Attempts
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// attemptJSON is one row of the request list.
type attemptJSON struct {
	At               time.Time `json:"at"`
	RequestID        string    `json:"request_id"`
	Attempt          int       `json:"attempt"`
	Model            string    `json:"model"`
	Requested        string    `json:"requested_as,omitempty"`
	Client           string    `json:"client,omitempty"`
	User             string    `json:"user"`
	Key              string    `json:"key"`
	Stream           bool      `json:"stream"`
	Outcome          string    `json:"outcome"`
	Status           int       `json:"status,omitempty"`
	Finish           string    `json:"finish_reason,omitempty"`
	Running          int       `json:"running"`
	QueueMS          float64   `json:"queue_ms"`
	TTFTMS           float64   `json:"ttft_ms"`
	RunMS            float64   `json:"run_ms"`
	PromptPerSec     float64   `json:"prompt_tok_per_sec"`
	GenPerSec        float64   `json:"gen_tok_per_sec"`
	PromptTokens     int       `json:"prompt_tokens"`
	CachedTokens     int       `json:"cached_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	TimedBy          string    `json:"timed_by"`
}

const (
	maxListedAttempts   = 500
	maxExportedAttempts = 100_000
)

// handleRequestsJSON lists single attempts, as JSON or CSV.
func (a *Admin) handleRequestsJSON(w http.ResponseWriter, r *http.Request) {
	f, rng, ok := a.readAttemptFilter(w, r)
	if !ok {
		return
	}
	bad := func(what string) { http.Error(w, "invalid "+what, http.StatusBadRequest) }
	q := r.URL.Query()
	// from and to, in Unix milliseconds, narrow the period.
	for name, t := range map[string]*time.Time{"from": &f.since, "to": &f.until} {
		if v := q.Get(name); v != "" {
			ms, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				bad(name)
				return
			}
			*t = time.UnixMilli(ms)
		}
	}
	switch q.Get("outcome") {
	case "":
	case "failed":
		f.failed = true
	default:
		bad("outcome")
		return
	}
	order := q.Get("sort")
	if order == "" {
		order = "recent"
	}
	if attemptOrders[order] == "" {
		bad("sort")
		return
	}
	asCSV := q.Get("format") == "csv"
	limit, most := 50, maxListedAttempts
	if asCSV {
		limit, most = maxExportedAttempts, maxExportedAttempts
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			bad("limit")
			return
		}
		limit = min(n, most)
	}

	seesClients := a.canDo(r, "fleet.view")
	list := []attemptJSON{}
	err := a.state.eachAttempt(f, order, limit, func(at *types.Attempt) error {
		j := attemptJSON{At: at.At.UTC(), RequestID: at.RequestID, Attempt: at.Number, Model: at.Model, Requested: at.Requested,
			User: at.Owner, Key: at.KeyLabel, Stream: at.Stream, Outcome: at.Outcome, Status: at.Status, Finish: at.Finish, Running: at.Running,
			QueueMS: math.Round(at.QueueMS), TTFTMS: math.Round(at.TTFTMS), RunMS: math.Round(at.RunMS),
			PromptPerSec: tokensPerSec(at.PrefillTokens, at.PrefillMS), GenPerSec: tokensPerSec(at.DecodeTokens, at.DecodeMS),
			PromptTokens: at.PromptTokens, CachedTokens: at.CachedTokens, CompletionTokens: at.CompletionTokens, TimedBy: "router"}
		if seesClients {
			j.Client = at.Client
		}
		if at.FromBackend {
			j.TimedBy = "backend"
		}
		list = append(list, j)
		return nil
	})
	if err != nil {
		a.log.Error("admin: request log query", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !asCSV {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"requests": list})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="llmesh-requests-`+rng.Name+`.csv"`)
	c := csv.NewWriter(w)
	c.Write([]string{"at", "request_id", "attempt", "model", "requested_as", "client", "user", "key", "stream", "outcome", "status", "finish_reason",
		"running", "queue_ms", "ttft_ms", "run_ms", "prompt_tok_per_sec", "gen_tok_per_sec", "prompt_tokens", "cached_tokens", "completion_tokens", "timed_by"})
	num := func(v float64) string {
		if v == 0 {
			return ""
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	for _, j := range list {
		c.Write([]string{j.At.Format("2006-01-02T15:04:05.000Z"), j.RequestID, strconv.Itoa(j.Attempt), csvText(j.Model), csvText(j.Requested), csvText(j.Client), csvText(j.User), csvText(j.Key),
			strconv.FormatBool(j.Stream), j.Outcome, num(float64(j.Status)), csvText(j.Finish), strconv.Itoa(j.Running),
			strconv.FormatFloat(j.QueueMS, 'f', -1, 64), num(j.TTFTMS), num(j.RunMS), num(j.PromptPerSec), num(j.GenPerSec),
			strconv.Itoa(j.PromptTokens), strconv.Itoa(j.CachedTokens), strconv.Itoa(j.CompletionTokens), j.TimedBy})
	}
	c.Flush()
}

func tokensPerSec(tokens int, ms float64) float64 {
	if ms <= 0 {
		return 0
	}
	return math.Round(float64(tokens)/ms*10000) / 10
}

// csvText stops a spreadsheet from running a name as a formula. Callers and
// workers choose some of these names.
func csvText(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
