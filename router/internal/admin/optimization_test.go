package admin

import (
	"slices"
	"testing"
	"time"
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
	if o := s.RequestOpts(); o.ResponseCache || o.ResponseCacheTTL != 10*time.Minute {
		t.Errorf("response cache defaults: %+v", o)
	}
	must(t, s.SetResponseCacheMinutes(5))
	if s.SetResponseCacheMinutes(0) == nil || s.RequestOpts().ResponseCacheTTL != 5*time.Minute {
		t.Error("response cache time not kept, or 0 accepted")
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
