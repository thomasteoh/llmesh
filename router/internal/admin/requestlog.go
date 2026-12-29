package admin

import (
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"

	"llmesh/pkg/types"
)

// The request log keeps one row for every attempt at a request, with its
// timings, sizes and outcome, and nothing of what was asked or answered. The
// hourly buckets in perf.go are smaller and kept for longer, but they hold only
// averages of what succeeded. This is what percentiles, short periods, failures
// and single slow requests are read from.

const (
	requestLogFlush  = 5 * time.Second
	requestLogBuffer = 20_000 // attempts held while the database cannot be written
	// requestLogMaxRows bounds the table whatever the days kept: about 150 MB.
	requestLogMaxRows = 500_000
	// DefaultRequestLogDays is how long attempts are kept unless configured.
	DefaultRequestLogDays = 30
)

const requestLogSchema = `
	CREATE TABLE IF NOT EXISTS request_log (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		at                INTEGER NOT NULL, -- when it ended, Unix milliseconds
		request_id        TEXT NOT NULL,
		attempt           INTEGER NOT NULL,
		model             TEXT NOT NULL,
		requested         TEXT NOT NULL,
		client            TEXT NOT NULL,
		owner             TEXT NOT NULL,
		key_label         TEXT NOT NULL,
		stream            INTEGER NOT NULL,
		outcome           TEXT NOT NULL,
		status            INTEGER NOT NULL,
		finish            TEXT NOT NULL,
		running           INTEGER NOT NULL,
		queue_ms          REAL NOT NULL,
		ttft_ms           REAL NOT NULL,
		run_ms            REAL NOT NULL,
		prefill_ms        REAL NOT NULL,
		prefill_tokens    INTEGER NOT NULL,
		decode_ms         REAL NOT NULL,
		decode_tokens     INTEGER NOT NULL,
		prompt_tokens     INTEGER NOT NULL,
		cached_tokens     INTEGER NOT NULL,
		completion_tokens INTEGER NOT NULL,
		from_backend      INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_request_log_at ON request_log(at);
	CREATE INDEX IF NOT EXISTS idx_request_log_model ON request_log(model, at);`

const attemptColumns = `at, request_id, attempt, model, requested, client, owner, key_label, stream, outcome, status, finish,
	running, queue_ms, ttft_ms, run_ms, prefill_ms, prefill_tokens, decode_ms, decode_tokens,
	prompt_tokens, cached_tokens, completion_tokens, from_backend`

func (s *State) addAttempts(as []types.Attempt) error {
	rows := make([][]any, len(as))
	for i, a := range as {
		rows[i] = []any{a.At.UnixMilli(), a.RequestID, a.Number, a.Model, a.Requested, a.Client, a.Owner, a.KeyLabel, a.Stream, a.Outcome, a.Status, a.Finish,
			a.Running, a.QueueMS, a.TTFTMS, a.RunMS, a.PrefillMS, a.PrefillTokens, a.DecodeMS, a.DecodeTokens,
			a.PromptTokens, a.CachedTokens, a.CompletionTokens, a.FromBackend}
	}
	return s.db.batchStat(`INSERT INTO request_log (`+attemptColumns+`) VALUES (?`+strings.Repeat(", ?", 23)+`)`, rows)
}

// pruneAttempts deletes attempts that ended before cutoff, and the oldest beyond
// maxRows.
func (s *State) pruneAttempts(cutoff time.Time, maxRows int) error {
	for _, q := range []struct {
		where string
		arg   int64
	}{
		{`at < ?`, cutoff.UnixMilli()},
		{`id <= (SELECT MAX(id) FROM request_log) - ?`, int64(maxRows)},
	} {
		// A little at a time, since nothing else can write meanwhile, not even
		// when a key was last used, which its request waits for.
		for {
			res, err := s.db.execStat(`DELETE FROM request_log WHERE id IN (SELECT id FROM request_log WHERE `+q.where+` LIMIT ?)`, q.arg, pruneBatch)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n < pruneBatch {
				break
			}
		}
	}
	return nil
}

const pruneBatch = 5000

// attemptFilter selects attempts. Empty fields select everything, except that
// owners, as everywhere, is nil for everyone's and empty for no one's.
type attemptFilter struct {
	since, until  time.Time
	owners        []string
	model, client string
	failed        bool
}

func (f attemptFilter) where() (string, []any) {
	q, args := ` WHERE at >= ? AND at < ?`, []any{f.since.UnixMilli(), f.until.UnixMilli()}
	q, args = ownerClause(q, args, "owner", "at", "at", f.owners)
	if f.model != "" {
		q, args = q+` AND model = ?`, append(args, f.model)
	}
	if f.client != "" {
		q, args = q+` AND client = ?`, append(args, f.client)
	}
	if f.failed {
		q += ` AND outcome NOT IN ('` + types.OutcomeOK + `', '` + types.OutcomeStopped + `')`
	}
	return q, args
}

// attemptOrders are the orders a list may be asked for in. The ones that look
// for something slow leave out attempts it was not measured for.
var attemptOrders = map[string]string{
	"recent":     ` ORDER BY at DESC, id DESC`,
	"ttft":       ` AND ttft_ms > 0 ORDER BY ttft_ms DESC`,
	"queue":      ` ORDER BY queue_ms DESC`,
	"run":        ` ORDER BY run_ms DESC`,
	"generation": ` AND decode_ms > 0 AND decode_tokens >= 8 AND (from_backend OR decode_ms >= 100) ORDER BY decode_tokens / decode_ms`,
}

// dropFalseSpeeds takes out of an attempt what routers up to v0.3.3 worked out
// wrongly: speeds of answers that came all at once, and prompt speeds that count
// cached tokens as evaluated. Neither is recorded any more.
func dropFalseSpeeds(a *types.Attempt) {
	if !a.FromBackend && a.DecodeMS > 0 && a.DecodeMS < types.MinObservedMS {
		a.DecodeMS, a.DecodeTokens, a.PrefillMS, a.PrefillTokens = 0, 0, 0, 0
	}
	if a.PrefillTokens = types.EvaluatedTokens(a.PrefillTokens, a.PromptTokens, a.CachedTokens); a.PrefillTokens == 0 {
		a.PrefillMS = 0
	}
}

// eachAttempt calls fn for the attempts f selects.
func (s *State) eachAttempt(f attemptFilter, order string, limit int, fn func(*types.Attempt) error) error {
	q, args := f.where()
	rows, err := s.db.Report(`SELECT `+attemptColumns+` FROM request_log`+q+attemptOrders[order]+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a types.Attempt
		var at int64
		if err := rows.Scan(&at, &a.RequestID, &a.Number, &a.Model, &a.Requested, &a.Client, &a.Owner, &a.KeyLabel, &a.Stream, &a.Outcome, &a.Status, &a.Finish,
			&a.Running, &a.QueueMS, &a.TTFTMS, &a.RunMS, &a.PrefillMS, &a.PrefillTokens, &a.DecodeMS, &a.DecodeTokens,
			&a.PromptTokens, &a.CachedTokens, &a.CompletionTokens, &a.FromBackend); err != nil {
			return err
		}
		a.At = time.UnixMilli(at)
		dropFalseSpeeds(&a)
		if err := fn(&a); err != nil {
			return err
		}
	}
	return rows.Err()
}

// attemptNames lists the models and clients in the attempts f selects.
func (s *State) attemptNames(f attemptFilter) (models, clients []string, err error) {
	for col, into := range map[string]*[]string{"model": &models, "client": &clients} {
		q, args := f.where()
		rows, err := s.db.Report(`SELECT DISTINCT `+col+` FROM request_log`+q+` AND `+col+` <> '' ORDER BY 1`, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, nil, err
			}
			*into = append(*into, name)
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
	}
	return models, clients, nil
}

// oldestAttempt is when the log begins, zero if it is empty.
func (s *State) oldestAttempt() (time.Time, error) {
	var at sql.NullInt64
	if err := s.db.ReportRow(`SELECT MIN(at) FROM request_log`).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

// RequestLog writes attempts to the request log, a few seconds behind so that no
// request waits for the database. Safe for concurrent use.
type RequestLog struct {
	state *State
	log   *slog.Logger
	days  int

	mu      sync.Mutex
	buf     []types.Attempt
	dropped int

	flushMu  sync.Mutex // one write at a time, in order
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

// NewRequestLog starts a log that keeps attempts for days. 0 or fewer keeps
// none, and deletes what an earlier setting left.
func NewRequestLog(state *State, days int, log *slog.Logger) *RequestLog {
	l := &RequestLog{state: state, log: log, days: max(days, 0), stop: make(chan struct{}), done: make(chan struct{})}
	go l.loop()
	return l
}

func (l *RequestLog) RecordAttempt(a types.Attempt) {
	if l.days == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buf) >= requestLogBuffer {
		l.dropped++
		return
	}
	l.buf = append(l.buf, a)
}

func (l *RequestLog) loop() {
	defer close(l.done)
	flush, prune := time.NewTicker(requestLogFlush), time.NewTicker(time.Hour)
	defer flush.Stop()
	defer prune.Stop()
	l.prune()
	for {
		select {
		case <-flush.C:
			l.Flush()
		case <-prune.C:
			l.prune()
		case <-l.stop:
			l.Flush()
			return
		}
	}
}

func (l *RequestLog) prune() {
	if err := l.state.pruneAttempts(time.Now().AddDate(0, 0, -l.days), requestLogMaxRows); err != nil {
		l.log.Warn("request log: prune failed", "error", err)
	}
}

// Flush writes what is waiting. On failure it goes back, to be tried again.
func (l *RequestLog) Flush() {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	buf, dropped := l.buf, l.dropped
	l.buf, l.dropped = nil, 0
	l.mu.Unlock()
	if dropped > 0 {
		l.log.Warn("request log: attempts dropped while the database could not be written", "count", dropped)
	}
	if len(buf) == 0 {
		return
	}
	if err := l.state.addAttempts(buf); err != nil {
		l.log.Warn("request log: write failed; will retry", "error", err)
		l.mu.Lock()
		l.buf = append(buf, l.buf...)
		l.mu.Unlock()
	}
}

// Close writes what is waiting and stops.
func (l *RequestLog) Close() {
	l.stopOnce.Do(func() { close(l.stop) })
	<-l.done
}
