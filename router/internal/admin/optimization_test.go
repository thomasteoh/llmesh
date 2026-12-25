package admin

import (
	"slices"
	"testing"
	"time"

	"llmesh/pkg/types"
)

func TestRequestOpts_DefaultsAndChoices(t *testing.T) {
	s := storeState(t)
	if o := s.RequestOpts(); !o.PrefixAffinity || !o.PrefixWait || o.Coalesce || o.CleanRequests || o.ClampParams || o.DropSystemLines != nil {
		t.Errorf("defaults: %+v", o)
	}
	must(t, s.SetRequestOpt("reqopt.prefix_affinity", false))
	must(t, s.SetDropSystemLines("  x-id: \n\nDate now\n"))
	if o := s.RequestOpts(); o.PrefixAffinity || !slices.Equal(o.DropSystemLines, []string{"x-id:", "Date now"}) {
		t.Errorf("after choosing: %+v", o)
	}
	if o := s.RequestOpts(); o.ResponseCache || o.OptimizationTuning != types.DefaultOptimizationTuning() {
		t.Errorf("response cache defaults: %+v", o)
	}
	must(t, s.SetRequestOptNumbers(map[string]string{"reqopt.response_cache_minutes": "5", "reqopt.keep_results": " 9 "}))
	// One bad value and none are stored.
	for _, bad := range []string{"0", "101", "x", "1.5"} {
		if s.SetRequestOptNumbers(map[string]string{"reqopt.keep_results": bad, "reqopt.response_cache_minutes": "7"}) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if o := s.RequestOpts(); o.ResponseCacheMinutes != 5 || o.KeepResults != 9 {
		t.Errorf("tuning not kept: %+v", o.OptimizationTuning)
	}
	must(t, s.SetRequestOptNumbers(map[string]string{"reqopt.keep_results": ""}))
	if o := s.RequestOpts(); o.KeepResults != 5 {
		t.Errorf("an empty value left %d, want the default", o.KeepResults)
	}
	for key, n := range optNumbers {
		d := types.DefaultOptimizationTuning()
		if v := *n.field(&d); v < n.Min || v > n.Max {
			t.Errorf("%s: default %d is out of range", key, v)
		}
	}
	// A beginning short enough to match most lines is a mistake.
	if s.SetDropSystemLines("a") == nil {
		t.Error("accepted a one-letter beginning")
	}
	must(t, s.SetDropSystemLines(""))
	if o := s.RequestOpts(); o.DropSystemLines != nil {
		t.Errorf("not cleared: %q", o.DropSystemLines)
	}
}

func TestPerfStats_CachedShare(t *testing.T) {
	var d PerfDelta
	d.add(PerfSample{Model: "m", PromptTokens: 1000, CachedTokens: 750})
	d.add(PerfSample{Model: "m"}) // no usage reported
	d.Model, d.Client, d.Bucket = "m", "alice/box", time.Now()
	s := storeState(t)
	must(t, s.AddPerfDelta(d))
	must(t, s.AddPerfDelta(d))
	got, err := s.PerfTotals(time.Now().Add(-2*time.Hour), time.Now().Add(2*time.Hour), nil)
	must(t, err)
	if got.PromptTokens != 2000 || got.CachedPct() != 75 {
		t.Errorf("%d prompt tokens, %v%% cached", got.PromptTokens, got.CachedPct())
	}
	if formatPct(got.CachedPct()) != "75%" || formatPct(0) != "" || formatPct(0.2) != "<1%" {
		t.Error("share shown wrongly")
	}
}
