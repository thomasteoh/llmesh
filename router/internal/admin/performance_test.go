package admin

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// logAdmin is a portal whose request log holds as.
func logAdmin(t testing.TB, as ...types.Attempt) *Admin {
	t.Helper()
	s, err := LoadState(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.addAttempts(as); err != nil {
		t.Fatal(err)
	}
	return &Admin{state: s, log: slog.Default(), RequestLogDays: 30}
}

// attempt is a finished one: 100 tokens at tps, a first token after ttft ms.
func attempt(ago time.Duration, model, client, owner string, tps, ttft float64) types.Attempt {
	return types.Attempt{At: time.Now().Add(-ago), RequestID: "r", Number: 1, Model: model, Client: client, Owner: owner, KeyLabel: owner + "/k",
		Outcome: types.OutcomeOK, Running: 1, TTFTMS: ttft, RunMS: ttft + 100/tps*1000, DecodeMS: 100 / tps * 1000, DecodeTokens: 100,
		PrefillMS: ttft, PrefillTokens: 200, PromptTokens: 800, CachedTokens: 600, CompletionTokens: 100, FromBackend: true}
}

func ask(t testing.TB, a *Admin, u User, fn http.HandlerFunc, query string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/x?"+query, nil)
	if tt, ok := t.(*testing.T); ok {
		r = actAs(tt, a, r, u)
	}
	fn(w, r)
	return w
}

func performance(t *testing.T, a *Admin, u User, query string) (out performanceJSON) {
	t.Helper()
	w := ask(t, a, u, a.handlePerformanceJSON, query)
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusOK || err != nil {
		t.Fatalf("%s: %d %v %s", query, w.Code, err, w.Body)
	}
	return out
}

var root, alice = User{Username: "root", Role: "admin"}, User{Username: "alice", Role: "member"}

func TestPerformance_Percentiles(t *testing.T) {
	var as []types.Attempt
	for i := 1; i <= 100; i++ {
		as = append(as, attempt(10*time.Minute, "m", "root/a", "root", float64(i), float64(i*10)))
	}
	failed := attempt(10*time.Minute, "m", "root/a", "root", 1000, 9999)
	failed.Outcome, failed.DecodeMS, failed.DecodeTokens = types.OutcomeTimeout, 0, 0
	short := attempt(10*time.Minute, "m", "root/a", "root", 1, 10)
	short.DecodeTokens, short.TTFTMS = 2, 0
	stopped := failed
	stopped.Outcome, stopped.Number, stopped.QueueMS = types.OutcomeStopped, 2, 5000
	got := performance(t, logAdmin(t, append(as, failed, short, stopped)...), root, "range=1h&step=1m")

	m := got.ByModel[0]
	if m.Attempts != 103 || m.Failed != 1 || m.Stopped != 1 || *m.CachedPct != 75 {
		t.Errorf("counts: %+v", m)
	}
	// For speeds the slow end is the low one. Failures, and answers of a couple
	// of tokens, say nothing about speed; a retry's wait is not a queue's.
	for key, want := range map[string][2]float64{"generation": {50, 5}, "ttft": {500, 950}, "queue": {0, 0}} {
		if s := m.Measures[key]; *s.Median != want[0] || *s.Tail != want[1] {
			t.Errorf("%s: got %v %v, want %v", key, *s.Median, *s.Tail, want)
		}
	}
	filled := 0
	for i, n := range got.Lines[0].Attempts {
		if n > 0 {
			filled++
			if n != 103 || got.Lines[0].Failed[i] != 1 {
				t.Errorf("point %d: %d attempts, %d failed", i, n, got.Lines[0].Failed[i])
			}
		} else if got.Lines[0].Measures["generation"][i].Median != nil {
			t.Error("a period with no requests has a speed")
		}
	}
	// An hour that begins inside a minute touches 61.
	if filled != 1 || got.Points < 60 || got.Points > 61 || got.StepMS != 60_000 {
		t.Errorf("filled %d of %d points of %d ms", filled, got.Points, got.StepMS)
	}
	if got.LogStart == 0 {
		t.Error("the log starts inside the period, which is not said")
	}
}

func TestPerformance_SplitAndBands(t *testing.T) {
	var as []types.Attempt
	for i := range 10 {
		for range i + 1 {
			as = append(as, attempt(time.Hour, fmt.Sprintf("m%d", i), "root/a", "root", 10, 10))
		}
	}
	big := attempt(time.Hour, "m9", "root/b", "root", 5, 10)
	big.PromptTokens, big.CachedTokens, big.Running = 9000, 0, 4
	a := logAdmin(t, append(as, big)...)
	got := performance(t, a, root, "split=model")
	var names []string
	for _, l := range got.Lines {
		names = append(names, l.Name)
	}
	if strings.Join(names, " ") != "m2 m3 m4 m5 m6 m7 m8 m9" || got.Dropped != 2 || len(got.ByModel) != 10 {
		t.Errorf("lines %v, %d dropped, %d in the table", names, got.Dropped, len(got.ByModel))
	}
	if len(got.BySize) != 2 || got.BySize[0].Name != "Under 500" || got.BySize[1].Name != "8k to 32k" {
		t.Errorf("sizes: %+v", got.BySize)
	}
	if len(got.ByLoad) != 2 || got.ByLoad[1].Name != "3 to 4" || *got.ByLoad[1].Measures["generation"].Median != 5 {
		t.Errorf("load: %+v", got.ByLoad)
	}
	// A filter narrows the figures but not what can be chosen next.
	got = performance(t, a, root, "model=m9&client=root/b")
	if got.Total.Attempts != 1 || len(got.Models) != 10 || len(got.Clients) != 2 {
		t.Errorf("filtered: %d attempts, %v, %v", got.Total.Attempts, got.Models, got.Clients)
	}
}

// Members see their own requests, and no client names: those say what machines
// other people have.
func TestPerformance_WhoSeesWhat(t *testing.T) {
	a := logAdmin(t)
	must(t, a.state.AddUser(alice)) // before their history, which a later account would not see
	must(t, a.state.addAttempts([]types.Attempt{attempt(time.Hour, "m", "root/a", "root", 10, 10), attempt(time.Hour, "m", "root/a", "alice", 10, 10)}))
	if got := performance(t, a, root, ""); got.Total.Attempts != 2 || len(got.ByClient) != 1 {
		t.Errorf("admin: %+v", got.Total)
	}
	w := ask(t, a, alice, a.handlePerformanceJSON, "")
	if strings.Contains(w.Body.String(), "root") || !strings.Contains(w.Body.String(), `"attempts":1`) {
		t.Errorf("member: %s", w.Body)
	}
	for _, format := range []string{"json", "csv"} {
		w = ask(t, a, alice, a.handleRequestsJSON, "format="+format)
		if strings.Contains(w.Body.String(), "root") || strings.Count(w.Body.String(), "alice/k") != 1 {
			t.Errorf("member's list as %s: %s", format, w.Body)
		}
	}
	for _, q := range []string{"split=client", "client=root/a"} {
		if w := ask(t, a, alice, a.handlePerformanceJSON, q); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
	if w := ask(t, a, alice, a.handleRequestsJSON, "client=root/a"); w.Code != http.StatusForbidden {
		t.Errorf("list by client: %d", w.Code)
	}
}

func TestPerformance_RequestList(t *testing.T) {
	slow, bad, old := attempt(3*time.Minute, "m", "root/a", "root", 2, 10), attempt(2*time.Minute, "m", "root/a", "root", 20, 30), attempt(3*time.Hour, "m", "root/a", "root", 30, 20)
	slow.RequestID, bad.RequestID, old.RequestID = "slow", "bad", "old"
	slow.Requested = "=cmd()"
	bad.Outcome, bad.Status = types.OutcomeError, 500
	a := logAdmin(t, slow, bad, old)
	ids := func(q string) string {
		var out struct{ Requests []attemptJSON }
		w := ask(t, a, root, a.handleRequestsJSON, q)
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %d %s", q, w.Code, w.Body)
		}
		var ids []string
		for _, r := range out.Requests {
			ids = append(ids, r.RequestID)
		}
		return strings.Join(ids, " ")
	}
	mid := time.Now().Add(-150 * time.Second).UnixMilli()
	for q, want := range map[string]string{
		"": "bad slow old", "range=1h": "bad slow", "sort=generation": "slow bad old", "sort=ttft": "bad old slow",
		"outcome=failed": "bad", "limit=1": "bad", "model=x": "", fmt.Sprintf("from=%d", mid): "bad", fmt.Sprintf("to=%d", mid): "slow old",
	} {
		if got := ids(q); got != want {
			t.Errorf("%q: got %q, want %q", q, got, want)
		}
	}
	for _, q := range []string{"range=2h", "sort=at", "outcome=x", "limit=0", "from=x"} {
		if w := ask(t, a, root, a.handleRequestsJSON, q); w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d", q, w.Code)
		}
	}
	rows, err := csv.NewReader(ask(t, a, root, a.handleRequestsJSON, "format=csv").Body).ReadAll()
	if err != nil || len(rows) != 4 || len(rows[0]) != len(rows[1]) {
		t.Fatalf("csv: %v %v", err, rows)
	}
	// A caller picks the name it asks for, and a spreadsheet would run this one.
	if rows[2][4] != "'=cmd()" || rows[2][17] != "2" {
		t.Errorf("csv row: %v", rows[2])
	}
}

func TestRequestLog(t *testing.T) {
	a := logAdmin(t, attempt(40*24*time.Hour, "old", "c", "root", 1, 1))
	count := func() (n int) {
		if err := a.state.db.QueryRow(`SELECT COUNT(*) FROM request_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	l := NewRequestLog(a.state, 30, slog.Default())
	in := attempt(0, "m", "root/a", "root", 10, 10)
	in.Requested, in.Stream, in.Status, in.Finish, in.QueueMS, in.At = "chat", true, 7, "stop", 3, in.At.Truncate(time.Millisecond).Add(-time.Second)
	l.RecordAttempt(in)
	l.Close()
	l.Close()
	if n := count(); n != 1 {
		t.Fatalf("%d rows, want the new one and not the expired one", n)
	}
	// Every field survives the trip.
	f := attemptFilter{since: in.At.Add(-time.Hour), until: in.At.Add(time.Hour)}
	if err := a.state.eachAttempt(f, "recent", 10, func(out *types.Attempt) error {
		out.At = in.At
		if !reflect.DeepEqual(*out, in) {
			t.Errorf("got  %+v\nwant %+v", *out, in)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	a.state.addAttempts([]types.Attempt{in, in, in})
	if err := a.state.pruneAttempts(time.Now().Add(-time.Hour), 2); err != nil || count() != 2 {
		t.Errorf("%d rows after pruning to 2: %v", count(), err)
	}
	// 0 days keeps nothing, old or new.
	off := NewRequestLog(a.state, 0, slog.Default())
	off.RecordAttempt(in)
	off.Close()
	if n := count(); n != 0 {
		t.Errorf("%d rows with the log off", n)
	}
}

// What cannot be written is kept for the next try.
func TestRequestLog_RetriesAFailedWrite(t *testing.T) {
	a := logAdmin(t)
	l := NewRequestLog(a.state, 30, slog.Default())
	defer l.Close()
	if _, err := a.state.db.Exec(`ALTER TABLE request_log RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	l.RecordAttempt(attempt(0, "a", "c", "root", 1, 1))
	l.Flush()
	if _, err := a.state.db.Exec(`ALTER TABLE away RENAME TO request_log`); err != nil {
		t.Fatal(err)
	}
	l.RecordAttempt(attempt(0, "b", "c", "root", 1, 1))
	l.Flush()
	models, _, err := a.state.attemptNames(attemptFilter{since: time.Now().Add(-time.Hour), until: time.Now().Add(time.Hour)})
	if err != nil || len(models) != 2 {
		t.Errorf("%v %v", models, err)
	}
}

func BenchmarkPerformance_FullLog(b *testing.B) {
	as := make([]types.Attempt, requestLogMaxRows)
	for i := range as {
		as[i] = attempt(time.Duration(i)*5*time.Second, fmt.Sprint("m", i%5), fmt.Sprint("root/", i%4), "root", float64(5+i%60), float64(100+i%900))
	}
	a := logAdmin(b, as...)
	a.state.AddUser(root)
	for _, q := range []string{"range=24h", "range=30d&split=model"} {
		b.Run(q, func(b *testing.B) {
			for b.Loop() {
				r := httptest.NewRequest(http.MethodGet, "/x?"+q, nil)
				r = a.withSubject(r, root)
				w := httptest.NewRecorder()
				a.handlePerformanceJSON(w, r)
				if w.Code != 200 {
					b.Fatal(w.Code, w.Body)
				}
			}
		})
	}
}

// Speeds that v0.3.3 got wrong and stored are not shown.
func TestPerformance_OldFalseSpeeds(t *testing.T) {
	burst := attempt(time.Minute, "burst", "u/a", "admin", 50, 36796)
	burst.FromBackend, burst.DecodeMS, burst.DecodeTokens = false, 0.038, 511
	good := attempt(time.Minute, "estimated", "u/a", "admin", 50, 400)
	good.FromBackend = false
	cached := attempt(time.Minute, "cached", "u/a", "admin", 50, 100)
	cached.PromptTokens, cached.CachedTokens, cached.PrefillTokens, cached.PrefillMS = 20000, 19900, 20000, 500
	a := logAdmin(t, burst, good, cached)
	out := performance(t, a, User{Username: "admin", Role: "admin"}, "range=1h")
	got := map[string]map[string]spread{}
	for _, m := range out.ByModel {
		got[m.Name] = m.Measures
	}
	if m := got["burst"]; m["generation"].Median != nil || m["prompt"].Median != nil || m["ttft"].Median == nil {
		t.Errorf("answer that came at once: %+v", m)
	}
	if m := got["estimated"]["generation"].Median; m == nil || *m != 50 {
		t.Errorf("good estimate lost: %v", m)
	}
	if m := got["cached"]["prompt"].Median; m == nil || *m != 200 {
		t.Errorf("prompt speed = %v, want the 100 evaluated tokens over 500ms", m)
	}
}

func TestQueryPerf_OldFalseSpeeds(t *testing.T) {
	a := logAdmin(t)
	hour := time.Now().UTC().Truncate(time.Hour)
	add := func(model string, samples, prefill, decode int, decodeMS float64, backend, prompt, cached int) {
		if _, err := a.state.db.Exec(`INSERT INTO perf_hourly (bucket, model, samples, prefill_samples, prefill_ms_sum, prefill_tokens, decode_samples, decode_ms_sum, decode_tokens, backend_samples, prompt_tokens, cached_tokens)
			VALUES (?, ?, ?, ?, 1000, ?, ?, ?, ?, ?, ?, ?)`, hour.Format(time.RFC3339), model, samples, samples, prefill, samples, decodeMS, decode, backend, prompt, cached); err != nil {
			t.Fatal(err)
		}
	}
	add("burst", 2, 200, 900, 4, 0, 200, 0)
	add("estimated", 2, 200, 100, 2000, 0, 200, 0)
	add("cached", 2, 20000, 100, 2000, 2, 20000, 19800)
	rows, err := a.state.QueryPerf(hour, hour.Add(time.Hour), "model", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]float64{"burst": {0, 0}, "estimated": {50, 200}, "cached": {50, 200}}
	for _, r := range rows {
		if got := [2]float64{r.GenTokensPerSec(), r.PromptTokensPerSec()}; got != want[r.Name] {
			t.Errorf("%s: generation and prompt speed %v, want %v", r.Name, got, want[r.Name])
		}
		delete(want, r.Name)
	}
	if len(want) != 0 {
		t.Errorf("missing %v", want)
	}
}
