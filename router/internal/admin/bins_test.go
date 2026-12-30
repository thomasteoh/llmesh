package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"llmesh/pkg/types"
)

func TestBins(t *testing.T) {
	utc := func(s string) time.Time { at, err := time.Parse(time.RFC3339, s); must(t, err); return at }
	now := utc("2026-12-30T10:20:00Z") // a Wednesday
	for _, tc := range []struct {
		length, step, offset time.Duration
		start                string
		n                    int
	}{
		{time.Hour, 15 * time.Minute, 0, "2026-12-30T09:15:00Z", 5},
		{day, 6 * time.Hour, 0, "2026-12-29T06:00:00Z", 5},
		{day, 6 * time.Hour, 11 * time.Hour, "2026-12-29T07:00:00Z", 5}, // 18:00 there
		{7 * day, day, 11 * time.Hour, "2026-12-22T13:00:00Z", 8},       // their midnight
		{7 * day, day, -8 * time.Hour, "2026-12-23T08:00:00Z", 8},
		{7 * day, day, 330 * time.Minute, "2026-12-22T18:30:00Z", 8},
		{30 * day, 7 * day, 0, "2026-11-30T00:00:00Z", 5}, // a Monday
	} {
		b := newBins(now.Add(-tc.length), now, tc.step, tc.offset)
		if !b.start.Equal(utc(tc.start)) || b.n != tc.n {
			t.Errorf("%v by %v at %v: %d from %v, want %d from %s", tc.length, tc.step, tc.offset, b.n, b.start, tc.n, tc.start)
		}
		// Every instant of the period is in exactly the part that contains it.
		for at := now.Add(-tc.length); at.Before(now); at = at.Add(7 * time.Minute) {
			i, ok := b.index(at)
			if !ok || at.Before(b.at(i)) || !at.Before(b.at(i+1)) {
				t.Fatalf("%v is in part %d (%v)", at, i, ok)
			}
		}
		if _, ok := b.index(b.start.Add(-time.Nanosecond)); ok {
			t.Error("a time before the first part is in one")
		}
	}
}

// Automatic merges finer parts, which only works if they divide the wider ones.
func TestStepsNest(t *testing.T) {
	for _, r := range perfRanges {
		fine := binSteps[r.Steps[0]].Length
		for _, s := range r.Steps {
			if l := binSteps[s].Length; l == 0 || l%fine != 0 || l > r.Length {
				t.Errorf("%s: step %q", r.Name, s)
			}
		}
	}
	for r, steps := range usageSteps {
		for _, s := range steps {
			if binSteps[s].Length < time.Hour {
				t.Errorf("%s: %q is shorter than usage is kept by", r, s)
			}
		}
	}
}

func TestPerformance_StepsAgree(t *testing.T) {
	var as []types.Attempt
	for i := range 40 {
		as = append(as, attempt(time.Duration(i*37)*time.Minute, "m", "root/a", "root", float64(10+i), 10))
	}
	a := logAdmin(t, as...)
	for _, step := range []string{"", "&step=auto", "&step=15m", "&step=1h", "&step=3h", "&step=6h"} {
		got := performance(t, a, root, "range=24h&tz=660"+step)
		n := 0
		for i, c := range got.Lines[0].Attempts {
			n += c
			if (got.Lines[0].Measures["generation"][i].Median != nil) != (c > 0) {
				t.Errorf("%s: point %d has %d attempts and speed %v", step, i, c, got.Lines[0].Measures["generation"][i].Median)
			}
		}
		if n != got.Total.Attempts || got.Total.Attempts != 39 || len(got.Lines[0].Attempts) != got.Points {
			t.Errorf("%s: %d in %d points, %d in all", step, n, got.Points, got.Total.Attempts)
		}
		if int64(got.Since+660*60000)%(got.StepMS) != 0 {
			t.Errorf("%s: begins at %d, not on a whole step there", step, got.Since)
		}
	}
}

func TestPerformance_AutoStep(t *testing.T) {
	step := func(n int, every time.Duration) string {
		var as []types.Attempt
		for i := range n {
			as = append(as, attempt(time.Duration(i)*every, "m", "root/a", "root", 10, 10))
		}
		return performance(t, logAdmin(t, as...), root, "range=24h").Step
	}
	var two []types.Attempt
	for i := range 100 {
		two = append(two, attempt(time.Duration(i)*14*time.Minute, []string{"a", "b"}[i%2], "root/a", "root", 10, 10))
	}
	if got := performance(t, logAdmin(t, two...), root, "range=24h&split=model").Step; got != "3h" {
		t.Errorf("split between two models: step %s, want 3h", got)
	}
	for _, tc := range []struct {
		n     int
		every time.Duration
		want  string
	}{{700, 2 * time.Minute, "15m"}, {100, 14 * time.Minute, "1h"}, {36, 40 * time.Minute, "3h"}, {3, 7 * time.Hour, "6h"}} {
		if got := step(tc.n, tc.every); got != tc.want {
			t.Errorf("%d attempts, one each %v: step %s, want %s", tc.n, tc.every, got, tc.want)
		}
	}
}

func TestStepAndClockAreChecked(t *testing.T) {
	a := logAdmin(t)
	for _, tc := range []struct {
		fn    http.HandlerFunc
		query string
		code  int
	}{
		{a.handlePerformanceJSON, "range=24h&step=1m", 400},
		{a.handlePerformanceJSON, "range=24h&tz=900", 400},
		{a.handlePerformanceJSON, "range=24h&tz=x", 400},
		{a.handleUsageJSON, "range=7d&step=15m", 400},
		{a.handleUsageJSON, "range=7d&step=1d&tz=-841", 400},
		{a.handleUsageJSON, "range=7d&step=1d&tz=-840", 200},
		{a.handlePerfJSON, "range=90d&step=7d&tz=660", 200},
	} {
		if w := ask(t, a, root, tc.fn, tc.query); w.Code != tc.code {
			t.Errorf("%s: %d, want %d", tc.query, w.Code, tc.code)
		}
	}
}

// Without a step the figures come as they always did.
func TestUsageWindowSteps(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 20, 0, 0, time.UTC)
	window := func(rng, query string) chartWindow {
		w, ok := readUsageWindow(httptest.NewRequest("GET", "/?"+query, nil), rng, now)
		if !ok {
			t.Fatalf("%s %s refused", rng, query)
		}
		return w
	}
	if w := window("30d", ""); !w.daily || w.step != "" || len(w.buckets) != 30 || w.buckets[29] != "2026-12-30" {
		t.Errorf("without a step: %+v", w)
	}
	w := window("7d", "step=1d&tz=660")
	if w.daily || len(w.buckets) != 8 || w.buckets[0] != "2026-12-22T13:00:00Z" || !w.since.Equal(time.Date(2026, 12, 22, 13, 0, 0, 0, time.UTC)) {
		t.Errorf("by their days: %+v", w)
	}
	// 12:00Z on the 23rd is still that day there; 13:00Z is the next.
	for bucket, want := range map[string]int{"2026-12-23T12:00:00Z": 0, "2026-12-23T13:00:00Z": 1, "2026-12-30T10:00:00Z": 7} {
		if i, ok := w.index(bucket); !ok || i != want {
			t.Errorf("%s is in part %d (%v), want %d", bucket, i, ok, want)
		}
	}
	if w := window("90d", "step=auto"); w.step != "7d" {
		t.Errorf("the default for 90d is %s", w.step)
	}
}
