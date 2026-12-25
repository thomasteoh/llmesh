package admin

import (
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
)

func storeState(t testing.TB) *State {
	t.Helper()
	s, err := LoadState(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	must(t, s.AddUser(User{Username: "bob", Role: "member"}))
	must(t, s.AddAPIKey(APIKey{Label: "k", Owner: "bob", KeyHash: HashSecret("sk"), Priority: "normal", CreatedAt: time.Now()}))
	return s
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func modelsFor(s *State, key string) []string {
	got, _ := s.AuthorizeModels(key, "/v1/chat/completions", "", "", []string{"m"},
		map[string]map[string]any{"m": s.ModelAttrs("m")})
	return got
}

// admit makes every call into State that serving one request does.
func admit(s *State, key string) {
	s.ValidAPIKey(key)
	s.MaxConcurrentFor(key)
	modelsFor(s, key)
	s.OwnerFor(key)
	s.PriorityFor(key)
	s.LabelFor(key)
	s.RequestOpts()
	s.AliasTargets()
}

// A usage chart reads for as long as it has rows to read. That must not hold up
// requests, or the writes made meanwhile.
func TestLongReadDoesNotBlockRequests(t *testing.T) {
	s := storeState(t)
	rows, err := s.db.Query(`SELECT value FROM settings`)
	must(t, err)
	defer rows.Close()
	rows.Next()

	done := make(chan bool, 1)
	go func() {
		ok := s.ValidAPIKey("sk") && len(modelsFor(s, "sk")) == 1
		ok = ok && s.SetRequestOpt("reqopt.clamp_params", true) == nil && s.RequestOpts().ClampParams
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Error("request refused while a read was open")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request waited for an open read")
	}
}

func TestServingAKnownKeyNeedsNoQuery(t *testing.T) {
	s := storeState(t)
	admit(s, "sk")
	s.db.r.Close()
	if !s.ValidAPIKey("sk") || len(modelsFor(s, "sk")) != 1 || s.LabelFor("sk") != "bob/k" {
		t.Error("a request with a known key read the database")
	}
}

// Everything cached must follow a change as soon as the call that made it
// returns.
func TestCachedAnswersFollowChanges(t *testing.T) {
	s := storeState(t)
	hash := HashSecret("sk")
	team, err := s.CreateTeam("ops", "Ops", "", "")
	must(t, err)
	must(t, s.AddAPIKey(APIKey{Label: "t", Owner: teamPrincipal(team.ID), KeyHash: HashSecret("tk"), CreatedAt: time.Now()}))
	valid := func(key string) func() any { return func() any { return s.ValidAPIKey(key) } }
	setDisabled := func(v bool) func() error {
		return func() error { return s.UpdateUser("bob", func(u *User) { u.Disabled = v }) }
	}
	for _, c := range []struct {
		name   string
		read   func() any
		change func() error
		want   any
	}{
		{"unknown key", valid("new"), func() error {
			return s.AddAPIKey(APIKey{Label: "new", Owner: "bob", KeyHash: HashSecret("new"), CreatedAt: time.Now()})
		}, true},
		{"priority", func() any { return s.PriorityFor("sk") },
			func() error { return s.UpdateAPIKeyPriority(hash, "high") }, types.PriorityHigh},
		{"max concurrent", func() any { return s.MaxConcurrentFor("sk") },
			func() error { return s.UpdateAPIKeyMaxConcurrent(hash, 3) }, 3},
		{"user disabled", valid("sk"), setDisabled(true), false},
		{"user enabled", valid("sk"), setDisabled(false), true},
		{"team joined", func() any { subj, _ := s.cachedSubject("bob"); return len(subj.Teams) },
			func() error { return s.AddTeamMember(team.ID, "bob", false) }, 1},
		{"team disabled", valid("tk"), func() error { return s.SetTeamDisabled(team.ID, true) }, false},
		{"pricing basis", func() any { return s.ModelAttrs("m")["pricing_basis"] },
			func() error { return s.SetModelPricing("m", 1, 1, BasisActual) }, BasisActual},
		{"pricing removed", func() any { return s.ModelAttrs("m")["pricing_basis"] },
			func() error { return s.DeleteModelPricing("m") }, nil},
		{"user attributes", func() any { subj, _ := s.cachedSubject("bob"); return subj.Attrs["site"] },
			func() error { return s.SetUserAttrs("bob", map[string]string{"site": "syd"}) }, "syd"},
		{"alias", func() any { return len(s.AliasMap()["a"]) },
			func() error { return s.AddAlias("a", "m") }, 1},
		{"role removed", func() any { return len(modelsFor(s, "sk")) },
			func() error { return s.Unbind(RoleBinding{Principal: "user:bob", Role: authz.RoleMember}) }, 0},
		{"key revoked", valid("sk"), func() error { return s.RevokeAPIKey("bob", hash, false) }, false},
	} {
		if before := c.read(); before == c.want {
			t.Errorf("%s: already %v before the change", c.name, before)
		}
		must(t, c.change())
		if got := c.read(); got != c.want {
			t.Errorf("%s: %v after the change, want %v", c.name, got, c.want)
		}
	}
}

func TestCachedKeyStillExpires(t *testing.T) {
	s := storeState(t)
	add := func(name string) {
		must(t, s.AddAPIKey(APIKey{Label: name, Owner: "bob", KeyHash: HashSecret(name),
			CreatedAt: time.Now(), ExpiresAt: time.Now().Add(1500 * time.Millisecond)}))
	}
	add("short")
	if !s.ValidAPIKey("short") {
		t.Fatal("refused before its expiry")
	}
	time.Sleep(1600 * time.Millisecond)
	if s.ValidAPIKey("short") {
		t.Error("accepted after its expiry")
	}

	add("broken")
	_, err := s.db.Exec(`UPDATE api_keys SET expires_at = 'soon' WHERE label = 'broken'`)
	must(t, err)
	if s.ValidAPIKey("broken") {
		t.Error("a key with an unreadable expiry was accepted")
	}
}

// A lookup that began before a change may have read the old state, so its answer
// must not be kept.
func TestCacheKeepsNoAnswerFromBeforeAChange(t *testing.T) {
	s := storeState(t)
	s.invalidate()
	s.db.r.SetMaxOpenConns(1)
	rows, err := s.db.Query(`SELECT value FROM settings`) // holds the only reader
	must(t, err)
	done := make(chan struct{})
	go func() {
		s.ValidAPIKey("sk")
		close(done)
	}()
	for s.db.r.Stats().WaitCount == 0 {
		time.Sleep(time.Millisecond)
	}
	s.invalidate()
	rows.Close()
	<-done
	if _, kept := s.cached().credentials.Load(HashSecret("sk")); kept {
		t.Error("an answer from before the change was kept")
	}
}

// A change must be visible to every request that starts after the call that
// made it returns, however busy the key is.
func TestDisablingAUserCutsOffABusyKey(t *testing.T) {
	s := storeState(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					s.ValidAPIKey("sk")
				}
			}
		})
	}
	for i := range 60 {
		off := i%2 == 0
		must(t, s.UpdateUser("bob", func(u *User) { u.Disabled = off }))
		for range 20 {
			if s.ValidAPIKey("sk") == off {
				t.Fatalf("round %d: disabled=%t but the key's answer is %t", i, off, off)
			}
		}
	}
}

func TestFailedFlushLosesNothingAndStoresNothingTwice(t *testing.T) {
	s := storeState(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	usage, perf := NewUsageRecorder(s, log), NewPerfRecorder(s, log)
	defer usage.Close()
	defer perf.Close()
	record := func() {
		for i := range 10 {
			label := fmt.Sprint(i)
			usage.RecordUsage("m", "bob", label, 10, 4, 5)
			perf.RecordPerf(PerfSample{Model: "m", Owner: "bob", KeyLabel: label, Client: "c"})
		}
	}
	record()
	// One row in ten is refused, so the others are written first or after it.
	for _, table := range []string{"usage_hourly", "perf_hourly"} {
		_, err := s.db.Exec(`CREATE TRIGGER no_` + table + ` BEFORE INSERT ON ` + table + ` WHEN NEW.key_label = '7'
			BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		must(t, err)
	}
	usage.Flush()
	perf.Flush()
	count := func(q string) (n int) { must(t, s.db.QueryRow(q).Scan(&n)); return n }
	if n := count(`SELECT (SELECT COUNT(*) FROM usage_hourly) + (SELECT COUNT(*) FROM perf_hourly)`); n != 0 {
		t.Errorf("a failed flush left %d rows behind", n)
	}
	for _, table := range []string{"usage_hourly", "perf_hourly"} {
		_, err := s.db.Exec(`DROP TRIGGER no_` + table)
		must(t, err)
	}
	record()
	usage.Flush()
	perf.Flush()
	if n := count(`SELECT SUM(requests) FROM usage_hourly`); n != 20 {
		t.Errorf("%d requests stored, want 20", n)
	}
	if n := count(`SELECT SUM(cached_prompt_tokens) FROM usage_hourly`); n != 80 {
		t.Errorf("%d cached tokens stored, want 80", n)
	}
	if n := count(`SELECT SUM(samples) FROM perf_hourly`); n != 20 {
		t.Errorf("%d samples stored, want 20", n)
	}
}

// --- Cost ---

var costHour = time.Date(2026, 7, 14, 9, 0, 0, 0, time.UTC)

func costOf(t *testing.T, s *State) (total UsageTotalsResult) {
	t.Helper()
	since, until := costHour.Add(-time.Hour), costHour.Add(time.Hour)
	total, err := s.UsageTotals(since, until, nil)
	must(t, err)
	rows, err := s.QueryUsage(since, until, "owner", true, nil)
	must(t, err)
	if len(rows) != 1 || rows[0].CostCounters != total.CostCounters || rows[0].CachedPromptTokens != total.CachedPromptTokens {
		t.Errorf("chart %+v and totals %+v disagree", rows, total)
	}
	return total
}

// A rate in a high-numbered currency used to overflow the sum, and with it
// every figure on the dashboard.
func TestCost_LargeRatesDoNotOverflow(t *testing.T) {
	s := storeState(t)
	rate, err := ParseRatePerMtok("240000") // about 15 USD in rupiah
	must(t, err)
	must(t, s.SetModelPricing("m", rate, rate, BasisActual))
	must(t, s.AddUsageDelta(UsageDelta{Bucket: costHour, Model: "m", Requests: 1, PromptTokens: 40_000_000}))
	if got := costOf(t, s).ActualCostMicro; got != 40*240_000*microPerUnit {
		t.Errorf("cost %d, want %d", got, int64(40*240_000*microPerUnit))
	}
}

func TestCost_MatchesExactArithmetic(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for range 40 {
		s := storeState(t)
		in, cached, out := rnd.Int63n(5e12), rnd.Int63n(5e6), rnd.Int63n(5e6)
		must(t, s.SetModelPricing("m", in, out, BasisEstimated))
		cachedRate := in
		if rnd.Intn(2) == 0 {
			cachedRate = cached
			must(t, s.SetCachedRate("m", &cached))
		}
		sum := new(big.Int)
		add := func(tokens, rate int64) { sum.Add(sum, new(big.Int).Mul(big.NewInt(tokens), big.NewInt(rate))) }
		for i := range 5 {
			d := UsageDelta{Bucket: costHour, KeyLabel: fmt.Sprint(i), Model: "m", Requests: 1,
				PromptTokens: rnd.Int63n(1e6), CompletionTokens: rnd.Int63n(1e6)}
			d.CachedPromptTokens = rnd.Int63n(d.PromptTokens + 1)
			must(t, s.AddUsageDelta(d))
			add(d.PromptTokens-d.CachedPromptTokens, in)
			add(d.CachedPromptTokens, cachedRate)
			add(d.CompletionTokens, out)
		}
		want := sum.Div(sum, big.NewInt(1_000_000)).Int64()
		if got := costOf(t, s).EstimatedCostMicro; got != want {
			t.Fatalf("rates %d/%d/%d: cost %d, want %d", in, cachedRate, out, got, want)
		}
	}
}

func TestCost_CachedTokensUseTheirOwnRateOnceSet(t *testing.T) {
	s := storeState(t)
	must(t, s.SetModelPricing("m", 2_000_000, 0, BasisActual))
	must(t, s.AddUsageDelta(UsageDelta{Bucket: costHour, Model: "m", Requests: 1,
		PromptTokens: 1_000_000, CachedPromptTokens: 600_000}))
	if got := costOf(t, s).ActualCostMicro; got != 2_000_000 {
		t.Errorf("no cached rate: cost %d, want the full input rate 2000000", got)
	}
	for _, c := range []struct{ rate, want int64 }{{500_000, 1_100_000}, {0, 800_000}} {
		must(t, s.SetCachedRate("m", &c.rate))
		if got := costOf(t, s).ActualCostMicro; got != c.want {
			t.Errorf("cached rate %d: cost %d, want %d", c.rate, got, c.want)
		}
	}
	must(t, s.SetCachedRate("m", nil))
	if got := costOf(t, s).ActualCostMicro; got != 2_000_000 {
		t.Errorf("cached rate cleared: cost %d, want 2000000", got)
	}
}

// A database from before cached tokens were counted keeps its figures.
func TestCost_UpgradeKeepsFigures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := LoadState(path)
	must(t, err)
	must(t, s.SetModelPricing("m", 2_000_000, 1_000_000, BasisActual))
	must(t, s.AddUsageDelta(UsageDelta{Bucket: costHour, Model: "m", Requests: 1, PromptTokens: 1_000_000, CompletionTokens: 1_000_000}))
	for _, q := range []string{
		`ALTER TABLE usage_hourly DROP COLUMN cached_prompt_tokens`,
		`ALTER TABLE model_pricing DROP COLUMN cached_ppm`,
	} {
		_, err := s.db.Exec(q)
		must(t, err)
	}
	s.db.Close()
	s, err = LoadState(path)
	must(t, err)
	defer s.db.Close()
	if got := costOf(t, s); got.ActualCostMicro != 3_000_000 || got.CachedPromptTokens != 0 {
		t.Errorf("after upgrade: %+v, want cost 3000000 and no cached tokens", got)
	}
}

func TestRecordUsageBoundsReportedTokens(t *testing.T) {
	s := storeState(t)
	r := NewUsageRecorder(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.RecordUsage("m", "bob", "wild", 1<<62, 1<<62, 1<<62)
	r.RecordUsage("m", "bob", "wild", 1<<62, 1<<62, 1<<62)
	r.RecordUsage("m", "bob", "odd", -5, 3, -1)
	r.RecordUsage("m", "bob", "odd", 10, 30, 0)
	r.Close()
	rows, err := s.QueryUsage(time.Now().Add(-2*time.Hour), time.Now().Add(time.Hour), "key", true, nil)
	must(t, err)
	if len(rows) != 2 {
		t.Fatalf("rows %+v", rows)
	}
	if odd := rows[0]; odd.PromptTokens != 10 || odd.CachedPromptTokens != 10 || odd.CompletionTokens != 0 {
		t.Errorf("odd counts stored as %+v", odd)
	}
	if wild := rows[1]; wild.PromptTokens != 2*maxTokensPerRequest || wild.CompletionTokens != 2*maxTokensPerRequest {
		t.Errorf("wild counts stored as %+v", wild)
	}
}

func TestPricingFormCachedRate(t *testing.T) {
	a := adminWithUser(t, "root", "admin")
	post := func(form url.Values) {
		t.Helper()
		form.Set("model", "m")
		form.Set("input_rate", "2")
		r := requestAs(t, a, "root")
		req := httptest.NewRequest(http.MethodPost, "/portal/settings/pricing", strings.NewReader(form.Encode())).WithContext(r.Context())
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		a.handleModelPricingUpdate(httptest.NewRecorder(), req)
	}
	shown := func() string {
		all, err := a.state.ModelPricingAll()
		must(t, err)
		return modelPricingRows(all, nil, nil)[0].CachedRate
	}
	for _, c := range []struct {
		form url.Values
		want string
	}{
		{url.Values{"cached_rate": {"0.5"}}, "0.5"},
		{url.Values{"cached_rate": {"junk"}}, "0.5"},
		{url.Values{}, "0.5"}, // field absent: left alone
		{url.Values{"cached_rate": {"0"}}, "0"},
		{url.Values{"cached_rate": {""}}, ""},
	} {
		post(c.form)
		if got := shown(); got != c.want {
			t.Errorf("after %v: cached rate %q, want %q", c.form, got, c.want)
		}
	}
}

// --- Benchmarks ---

// BenchmarkAdmit is the state lookups made to admit one request.
func BenchmarkAdmit(b *testing.B) {
	s := storeState(b)
	admit(s, "sk")
	b.ReportAllocs()
	b.RunParallel(func(p *testing.PB) {
		for p.Next() {
			admit(s, "sk")
		}
	})
}

func BenchmarkFlush200(b *testing.B) {
	s := storeState(b)
	r := &PerfRecorder{state: s, log: slog.New(slog.NewTextHandler(io.Discard, nil)), buf: map[perfKey]*PerfDelta{}}
	for b.Loop() {
		for i := range 200 {
			r.RecordPerf(PerfSample{Model: "m", Owner: "bob", KeyLabel: fmt.Sprint(i), Client: "c"})
		}
		r.Flush()
	}
}
