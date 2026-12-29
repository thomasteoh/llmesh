package admin

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"llmesh/pkg/types"
)

// Usage tracking: every completed inference request is accumulated into an
// hourly bucket keyed by (owner, api-key label, model) and persisted in the
// state database, so token usage can be charted over time in the portal.
// Writes are buffered in memory and flushed periodically to keep the request
// completion path off the database.

// usageRetention is how long hourly usage buckets are kept before pruning.
const usageRetention = 90 * 24 * time.Hour

// usageFlushInterval is how often buffered usage deltas are written out.
const usageFlushInterval = 30 * time.Second

// UsageDelta is one accumulated bucket of usage counters.
type UsageDelta struct {
	Bucket           time.Time // UTC, truncated to the hour
	Owner            string
	KeyLabel         string // "owner/label" of the API key
	Model            string
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	// CachedPromptTokens is the part of PromptTokens a backend served from its
	// prompt cache.
	CachedPromptTokens int64
}

// AddUsageDelta merges a delta into its hourly bucket (upsert-add).
func (s *State) AddUsageDelta(d UsageDelta) error { return s.addUsageDeltas([]UsageDelta{d}) }

// addUsageDeltas merges deltas into their hourly buckets, all or none.
func (s *State) addUsageDeltas(ds []UsageDelta) error {
	rows := make([][]any, len(ds))
	for i, d := range ds {
		rows[i] = []any{
			d.Bucket.UTC().Truncate(time.Hour).Format(time.RFC3339),
			d.Owner, d.KeyLabel, d.Model,
			d.Requests, d.PromptTokens, d.CompletionTokens, d.CachedPromptTokens,
		}
	}
	return s.db.batchStat(`
		INSERT INTO usage_hourly (bucket, owner, key_label, model, requests, prompt_tokens, completion_tokens, cached_prompt_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket, owner, key_label, model) DO UPDATE SET
			requests             = requests + excluded.requests,
			prompt_tokens        = prompt_tokens + excluded.prompt_tokens,
			completion_tokens    = completion_tokens + excluded.completion_tokens,
			cached_prompt_tokens = cached_prompt_tokens + excluded.cached_prompt_tokens`, rows)
}

// UsageModels returns every distinct model with recorded usage, oldest retained
// bucket onward. Needed by the pricing UI: because rates apply retroactively, the
// models worth pricing include ones no longer served by any client — a retired
// model still owns its share of a historical bill, and would otherwise be
// unpriceable through the portal.
func (s *State) UsageModels() ([]string, error) {
	rows, err := s.db.Report(`SELECT DISTINCT model FROM usage_hourly WHERE model <> '' ORDER BY model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PruneUsageBefore deletes usage buckets older than cutoff.
func (s *State) PruneUsageBefore(cutoff time.Time) error {
	_, err := s.db.execStat(`DELETE FROM usage_hourly WHERE bucket < ?`,
		cutoff.UTC().Format(time.RFC3339))
	return err
}

// UsageRow is one (name, bucket) cell of aggregated usage.
type UsageRow struct {
	Bucket           string // RFC3339 hour or YYYY-MM-DD day, per query granularity
	Name             string // model, owner, or key label depending on grouping
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	// CachedPromptTokens is the part of PromptTokens served from a prompt cache.
	CachedPromptTokens int64
	CostCounters
}

// CostCounters are the money figures derived from token counts and the model
// rates in force at query time. Charged and estimated are kept apart at every
// grouping so a modelled figure is never added into a real one; unpriced counts
// the requests that contributed no cost at all, which is what stops a total from
// looking complete when it is not.
type CostCounters struct {
	ActualCostMicro    int64 `json:"actual_cost_micro"`
	EstimatedCostMicro int64 `json:"estimated_cost_micro"`
	UnpricedRequests   int64 `json:"unpriced_requests"`
}

// TotalCostMicro is charged plus estimated. Only meaningful where the split has
// already been shown, or the estimate would masquerade as spend.
func (c CostCounters) TotalCostMicro() int64 { return c.ActualCostMicro + c.EstimatedCostMicro }

// usageSums is what every usage query selects: requests, prompt, completion and
// cached tokens, charged and estimated cost, and unpriced requests. Each is 0
// over no rows.
//
// A model with no pricing row joins to NULL and contributes zero via COALESCE,
// while still being counted as unpriced. Rows are attributed to estimated
// unless the basis says otherwise, so an unrecognised basis value errs toward
// "not a real charge".
var usageSums = `COALESCE(SUM(u.requests), 0), COALESCE(SUM(u.prompt_tokens), 0),
	COALESCE(SUM(u.completion_tokens), 0), COALESCE(SUM(u.cached_prompt_tokens), 0),
	` + costSum(`COALESCE(p.basis, '') = 'actual'`) + `,
	` + costSum(`COALESCE(p.basis, '') <> 'actual'`) + `,
	COALESCE(SUM(CASE WHEN COALESCE(p.input_ppm, 0) = 0 AND COALESCE(p.output_ppm, 0) = 0
		AND COALESCE(p.cached_ppm, 0) = 0 THEN u.requests ELSE 0 END), 0)`

// costSum is the SQL for the cost of the rows matching cond, rounded down once
// for the whole group so that many small requests are not eroded by repeated
// truncation. Whole and fractional micro-units per token are summed apart,
// because tokens times a rate in a high-numbered currency does not fit in 64
// bits and SUM fails when it runs over; the result is the same.
func costSum(cond string) string {
	at := func(part string) string {
		rate := func(ppm string) string { return "(COALESCE(" + ppm + ", 0) " + part + " 1000000)" }
		return "COALESCE(SUM(CASE WHEN " + cond + ` THEN
		(u.prompt_tokens - u.cached_prompt_tokens) * ` + rate("p.input_ppm") + `
		+ u.cached_prompt_tokens * ` + rate("p.cached_ppm, p.input_ppm") + `
		+ u.completion_tokens * ` + rate("p.output_ppm") + ` END), 0)`
	}
	return at("/") + " + " + at("%") + " / 1000000"
}

// usageFrom joins recorded usage to the rates currently in force. A LEFT JOIN is
// required, not an inner one: unpriced models must still appear in token and
// request figures.
const usageFrom = ` FROM usage_hourly u LEFT JOIN model_pricing p ON p.model = u.model`

// QueryUsage returns usage between since and until (exclusive), grouped by
// groupBy ("model", "owner", or "key") per bucket. daily=true aggregates the
// hourly buckets into days (bucket format YYYY-MM-DD); otherwise buckets are
// RFC3339 hours. If owner is non-empty, only that owner's usage is included.
func (s *State) QueryUsage(since, until time.Time, groupBy string, daily bool, owners []string) ([]UsageRow, error) {
	// Columns are qualified because the pricing join puts a second `model` in scope.
	var nameCol string
	switch groupBy {
	case "model":
		nameCol = "u.model"
	case "owner":
		nameCol = "u.owner"
	case "key":
		nameCol = "u.key_label"
	default:
		return nil, fmt.Errorf("invalid group %q", groupBy)
	}
	bucketExpr := "u.bucket"
	if daily {
		bucketExpr = "substr(u.bucket, 1, 10)"
	}
	q := `SELECT ` + bucketExpr + ` AS b, ` + nameCol + `, ` + usageSums + usageFrom + ` WHERE u.bucket >= ? AND u.bucket < ?`
	args := []any{since.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)}
	q, args = ownerClause(q, args, "u.owner", owners)
	q += ` GROUP BY b, ` + nameCol + ` ORDER BY b, ` + nameCol
	rows, err := s.db.Report(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Bucket, &r.Name, &r.Requests, &r.PromptTokens, &r.CompletionTokens, &r.CachedPromptTokens,
			&r.ActualCostMicro, &r.EstimatedCostMicro, &r.UnpricedRequests); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageTotalsResult is the aggregate read shape. Deliberately not UsageDelta:
// cost is derived at read time and never written, so a struct that AddUsageDelta
// accepts must not carry money fields someone could set and expect to persist.
type UsageTotalsResult struct {
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	// CachedPromptTokens is the part of PromptTokens served from a prompt cache.
	CachedPromptTokens int64
	CostCounters
}

// UsageTotals sums usage between since and until for one owner ("" = all),
// including cost under the rates currently in force.
func (s *State) UsageTotals(since, until time.Time, owners []string) (UsageTotalsResult, error) {
	q := `SELECT ` + usageSums + usageFrom + ` WHERE u.bucket >= ? AND u.bucket < ?`
	args := []any{since.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)}
	q, args = ownerClause(q, args, "u.owner", owners)
	var t UsageTotalsResult
	err := s.db.ReportRow(q, args...).Scan(&t.Requests, &t.PromptTokens, &t.CompletionTokens, &t.CachedPromptTokens,
		&t.ActualCostMicro, &t.EstimatedCostMicro, &t.UnpricedRequests)
	return t, err
}

// --- Buffered recorder ---

type usageKey struct {
	bucket   time.Time
	owner    string
	keyLabel string
	model    string
}

// UsageRecorder buffers per-request usage in memory and flushes the merged
// deltas to the state database on an interval. Safe for concurrent use.
type UsageRecorder struct {
	state *State
	log   *slog.Logger

	mu  sync.Mutex
	buf map[usageKey]*UsageDelta

	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

// NewUsageRecorder creates a recorder and starts its flush loop.
func NewUsageRecorder(state *State, log *slog.Logger) *UsageRecorder {
	r := &UsageRecorder{
		state: state,
		log:   log,
		buf:   make(map[usageKey]*UsageDelta),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go r.loop()
	return r
}

// maxTokensPerRequest bounds what one request can add. Token counts come from
// the backend by way of the client, and a wild one would otherwise put a whole
// 90-day total out of range.
const maxTokensPerRequest = types.MaxTokensPerRequest

// RecordUsage accumulates usage for one completed request. cached is the part of
// prompt that was served from a prompt cache. Satisfies the API handler's
// usage-recorder interface.
func (r *UsageRecorder) RecordUsage(model, owner, keyLabel string, prompt, cached, completion int) {
	if model == "" {
		return
	}
	prompt = min(max(prompt, 0), maxTokensPerRequest)
	cached = min(max(cached, 0), prompt)
	completion = min(max(completion, 0), maxTokensPerRequest)
	now := r.state.now()
	k := usageKey{
		bucket:   now.UTC().Truncate(time.Hour),
		owner:    owner,
		keyLabel: keyLabel,
		model:    model,
	}
	r.mu.Lock()
	d, ok := r.buf[k]
	if !ok {
		d = &UsageDelta{Bucket: k.bucket, Owner: owner, KeyLabel: keyLabel, Model: model}
		r.buf[k] = d
	}
	d.Requests++
	d.PromptTokens += int64(prompt)
	d.CompletionTokens += int64(completion)
	d.CachedPromptTokens += int64(cached)
	r.mu.Unlock()
	r.state.ledger.record(now, owner, keyLabel, model,
		tokenCount{prompt: int64(prompt), cached: int64(cached), completion: int64(completion)})
}

func (r *UsageRecorder) loop() {
	defer close(r.done)
	ticker := time.NewTicker(usageFlushInterval)
	defer ticker.Stop()
	// Prune old buckets once per day; the first prune runs on startup.
	prune := time.NewTicker(24 * time.Hour)
	defer prune.Stop()
	r.pruneOld()
	for {
		select {
		case <-ticker.C:
			r.Flush()
		case <-prune.C:
			r.pruneOld()
		case <-r.stop:
			r.Flush()
			return
		}
	}
}

func (r *UsageRecorder) pruneOld() {
	r.state.ledger.prune(r.state.now())
	if err := r.state.PruneUsageBefore(time.Now().Add(-usageRetention)); err != nil {
		r.log.Warn("usage: prune failed", "error", err)
	}
	if err := r.state.PruneAuditBefore(time.Now().Add(-auditRetention)); err != nil {
		r.log.Warn("audit: prune failed", "error", err)
	}
}

// Flush writes all buffered deltas to the database in one transaction. If that
// fails they go back in the buffer, so a passing error loses nothing.
func (r *UsageRecorder) Flush() {
	r.mu.Lock()
	buf := r.buf
	r.buf = make(map[usageKey]*UsageDelta)
	r.mu.Unlock()
	if len(buf) == 0 {
		return
	}
	ds := make([]UsageDelta, 0, len(buf))
	for _, d := range buf {
		ds = append(ds, *d)
	}
	err := r.state.addUsageDeltas(ds)
	if err == nil {
		return
	}
	r.log.Warn("usage: flush failed; will retry", "error", err)
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, d := range buf {
		cur, ok := r.buf[k]
		if !ok {
			r.buf[k] = d
			continue
		}
		cur.Requests += d.Requests
		cur.PromptTokens += d.PromptTokens
		cur.CompletionTokens += d.CompletionTokens
		cur.CachedPromptTokens += d.CachedPromptTokens
	}
}

// Close flushes outstanding usage and stops the flush loop.
func (r *UsageRecorder) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

// ownerClause narrows a usage or perf query to a set of owners. nil means
// every owner; an empty non-nil set matches nothing, so a viewer entitled to
// no one's data sees none rather than everyone's.
func ownerClause(q string, args []any, col string, owners []string) (string, []any) {
	if owners == nil {
		return q, args
	}
	if len(owners) == 0 {
		return q + " AND 0", args
	}
	q += " AND " + col + " IN (?" + strings.Repeat(", ?", len(owners)-1) + ")"
	for _, o := range owners {
		args = append(args, o)
	}
	return q, args
}
