package scheduler

import (
	"sort"
	"sync"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/reqopt"
)

// Backends keep the prompts they have evaluated and skip the part a new prompt
// shares with one of them. The router cannot see those caches, so it remembers
// which prompts it sent where and assumes a recent one is still held. Nothing
// here relies on a particular backend: a wrong guess costs a less even spread,
// and the one decision that costs time (holding a request) is only made for a
// client whose own usage reports have borne the guesses out.
const (
	// warmTTL is how long a prompt is assumed to be held, up to twice that.
	// It is measured from dispatch, so it has to outlast the longest turn and
	// the user's thinking time after it.
	warmTTL = 45 * time.Minute
	// warmMaxBlocks bounds what is remembered for one model on one client,
	// at 64 MB of prompt text.
	warmMaxBlocks = 32768
	// minWarmBlocks is the shortest match worth acting on, about 1,000 tokens.
	minWarmBlocks = 4
	// jobCostBlocks is how much of a match one running job on the client
	// outweighs. It keeps a system prompt that many conversations open with
	// from piling them all onto one client while others stand idle, and
	// still returns a long conversation to its own.
	jobCostBlocks = 8
	// warmHeadStart is how much earlier a request counts as having arrived on
	// a client that holds its whole prompt, and in proportion for a part. So a
	// system prompt all requests share gives none of them an edge over the one
	// whose conversation is there. Being bounded, it cannot starve others.
	warmHeadStart = 30 * time.Second

	// A request is held for a busy client only for a match this much longer
	// than the free client's, about 4,000 tokens, and never beyond maxHold.
	minHoldBlocks = 16
	maxHold       = 20 * time.Second

	// tokensPerBlock is for turning blocks into time, at 4 bytes a token.
	tokensPerBlock = reqopt.PrefixBlockBytes / 4
)

// headStart is what a request gets on a client holding warm blocks of its chain.
func headStart(warm int, chain []uint64) time.Duration {
	if warm == 0 {
		return 0
	}
	return warmHeadStart * time.Duration(warm) / time.Duration(len(chain))
}

// servedKey is one model on one client connection.
type servedKey struct{ client, model string }

// warmSet holds the prefix blocks sent to one servedKey, in two generations so
// the old ones can be dropped without tracking each one's age. A chain is
// always recorded whole, so if a block is present so are all before it.
type warmSet struct {
	cur, old map[uint64]struct{}
	turned   time.Time // when cur was started
}

func (w *warmSet) has(b uint64) bool {
	if _, ok := w.cur[b]; ok {
		return true
	}
	_, ok := w.old[b]
	return ok
}

// warmIndex is used by the dispatch loop alone, so it needs no lock.
type warmIndex map[servedKey]*warmSet

func (x warmIndex) record(k servedKey, chain []uint64, now time.Time) {
	if len(chain) == 0 {
		return
	}
	w := x[k]
	if w == nil {
		w = &warmSet{cur: map[uint64]struct{}{}, turned: now}
		x[k] = w
	}
	if len(w.cur) > 0 && len(w.cur)+len(chain) > warmMaxBlocks {
		w.cur, w.old, w.turned = map[uint64]struct{}{}, w.cur, now
	}
	for _, b := range chain {
		w.cur[b] = struct{}{}
	}
}

// matched is how many leading blocks of chain k has been sent.
func (x warmIndex) matched(k servedKey, chain []uint64) int {
	w := x[k]
	if w == nil {
		return 0
	}
	return sort.Search(len(chain), func(i int) bool { return !w.has(chain[i]) })
}

// expire ages the generations; called once per drain.
func (x warmIndex) expire(now time.Time) {
	for k, w := range x {
		if now.Sub(w.turned) < warmTTL {
			continue
		}
		w.cur, w.old, w.turned = map[uint64]struct{}{}, w.cur, now
		if len(w.old) == 0 {
			delete(x, k)
		}
	}
}

// served is what completed requests have shown about one servedKey.
type served struct {
	rate float64 // prompt tokens evaluated per second; 0 is unknown
	hits float64 // share of expected cache hits the backend confirmed
	at   time.Time
}

type servedStats struct {
	mu sync.Mutex
	m  map[servedKey]served
}

func (s *servedStats) get(k servedKey) served {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k]
}

func (s *servedStats) expire(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m {
		if now.Sub(v.at) > 2*warmTTL {
			delete(s.m, k)
		}
	}
}

// Observe learns from a completed request: how fast the client evaluates
// prompts, and whether it really held the prompt it was expected to. cached is
// the prompt tokens it reported reusing; a backend that reports none is never
// waited for. Safe to call from any goroutine.
func (s *Scheduler) Observe(clientID string, req types.InferenceRequest, prefillTokens int, prefillMS float64, cached int) {
	const weight = 0.3
	k := servedKey{clientID, req.Model}
	s.served.mu.Lock()
	defer s.served.mu.Unlock()
	v := s.served.m[k]
	// A short prompt's time is mostly overhead and says little about speed.
	if prefillTokens >= 256 && prefillMS > 0 {
		rate := float64(prefillTokens) / (prefillMS / 1000)
		if v.rate == 0 {
			v.rate = rate
		} else {
			v.rate += weight * (rate - v.rate)
		}
	}
	if req.WarmBlocks >= minWarmBlocks {
		hit := 0.0
		if cached >= req.WarmBlocks*tokensPerBlock/2 {
			hit = 1
		}
		v.hits += weight * (hit - v.hits)
	}
	v.at = time.Now()
	s.served.m[k] = v
}

// warmHome is a client worth holding a request for.
type warmHome struct {
	client string
	blocks int
	tier   int
}

// holdFor is how long after its arrival a request should be kept from a client
// that would have to evaluate gain blocks a busy one already holds. Waiting as
// long as the evaluation takes, and no longer, means that even if the busy
// client never frees up the request loses at most what it stood to gain.
func holdFor(gain int, rate float64) time.Duration {
	if gain < minHoldBlocks || rate <= 0 {
		return 0
	}
	saved := time.Duration(float64(gain*tokensPerBlock) / rate * float64(time.Second))
	return min(saved, maxHold)
}
