package admin

import (
	"net/http"
	"strconv"
	"time"
)

// binStep is a length of time that the points of a chart may cover.
type binStep struct {
	Name, Label string
	Length      time.Duration
}

const day = 24 * time.Hour

var binSteps = map[string]binStep{
	"1m":  {"1m", "1 minute", time.Minute},
	"5m":  {"5m", "5 minutes", 5 * time.Minute},
	"15m": {"15m", "15 minutes", 15 * time.Minute},
	"30m": {"30m", "30 minutes", 30 * time.Minute},
	"1h":  {"1h", "1 hour", time.Hour},
	"3h":  {"3h", "3 hours", 3 * time.Hour},
	"6h":  {"6h", "6 hours", 6 * time.Hour},
	"1d":  {"1d", "1 day", day},
	"7d":  {"7d", "1 week", 7 * day},
}

// firstMonday starts the grids, so that weeks begin on a Monday.
var firstMonday = time.Date(1970, 1, 5, 0, 0, 0, 0, time.UTC)

// bins divides a period into equal parts that begin on whole steps of the
// viewer's clock: days at their midnight, not at UTC's. The offset is one
// number for the whole period, so that every part is equally long; across a
// change of daylight saving time, days before it begin an hour out.
type bins struct {
	start time.Time // of the first, which may be before the period
	step  time.Duration
	n     int
}

func newBins(since, until time.Time, step, offset time.Duration) bins {
	into := since.Add(offset).Sub(firstMonday) % step
	if into < 0 {
		into += step
	}
	b := bins{start: since.Add(-into).UTC(), step: step}
	b.n = int((until.Sub(b.start) + step - 1) / step)
	return b
}

// index is the part t falls in, false if it is in none.
func (b bins) index(t time.Time) (int, bool) {
	if t.Before(b.start) {
		return 0, false
	}
	i := int(t.Sub(b.start) / b.step)
	return i, i < b.n
}

func (b bins) at(i int) time.Time { return b.start.Add(time.Duration(i) * b.step) }

// readOffset reads the viewer's clock, tz, in minutes ahead of UTC.
func readOffset(r *http.Request) (time.Duration, bool) {
	v := r.URL.Query().Get("tz")
	if v == "" {
		return 0, true
	}
	m, err := strconv.Atoi(v)
	return time.Duration(m) * time.Minute, err == nil && m >= -14*60 && m <= 14*60
}

// readStep reads step, which must be one of the names offered. ok is false if
// it is not; an empty name is left to the caller.
func readStep(r *http.Request, offered []string) (s binStep, ok bool) {
	name := r.URL.Query().Get("step")
	if name == "" || name == "auto" {
		return s, true
	}
	for _, o := range offered {
		if o == name {
			return binSteps[name], true
		}
	}
	return s, false
}

// Automatic steps are the shortest that leave a chart readable: enough parts
// with something in them to show a course, and enough requests in each for its
// median to mean something.
const (
	autoFilled   = 3 // one part in this many has requests
	autoRequests = 3 // in the average part that has any
)

// autoStep picks a step given the number of requests in each part of the finest,
// which are shared between a number of lines.
func autoStep(fine bins, counts []int, lines int, since, until time.Time, offset time.Duration, offered []string) binStep {
	var last binStep
	for _, name := range offered {
		last = binSteps[name]
		coarse := newBins(since, until, last.Length, offset)
		per := make([]int, coarse.n)
		total, filled := 0, 0
		for i, c := range counts {
			if j, ok := coarse.index(fine.at(i)); ok && c > 0 {
				if per[j] == 0 {
					filled++
				}
				per[j] += c
				total += c
			}
		}
		if filled*autoFilled >= coarse.n && total >= filled*autoRequests*lines {
			break
		}
	}
	return last
}
