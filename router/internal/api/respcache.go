package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/dedup"
	"llmesh/router/internal/respcache"
)

// tap passes an answer's chunks on to whoever else wants them: requests
// coalesced onto this one, and the response cache. nil does nothing.
type tap struct {
	dedup *dedup.Registry
	hash  string // the request's registry entry; "" if it has none
	rec   *respcache.Recording
	// check holds the answer back until it is known to be good; nil does not.
	check *checker
	// again queues the request once more, as it was first queued.
	again func()
}

// receive returns the chunk to handle in place of c, and where the ones after
// it come from if that has changed. See checker.
func (t *tap) receive(c types.ChunkMsg) (types.ChunkMsg, <-chan *types.ChunkMsg) {
	if t == nil || t.check == nil {
		return c, nil
	}
	return t.check.receive(c)
}

func (t *tap) forward(c types.ChunkMsg) {
	if t == nil {
		return
	}
	if t.hash != "" {
		t.dedup.Forward(t.hash, c)
	}
	if t.rec != nil {
		t.rec.Add(c)
	}
}

// reset drops the output of an attempt that another is about to replace.
func (t *tap) reset() {
	if t == nil {
		return
	}
	if t.hash != "" {
		t.dedup.Reset(t.hash)
	}
	if t.rec != nil {
		t.rec.Reset()
	}
	if t.check != nil {
		t.check.reset()
	}
}

// cachePlan is how one request may use the response cache.
type cachePlan struct {
	maxAge time.Duration // of an answer it accepts; 0 accepts none
	store  bool
}

// planCache decides that. Only a request that asks for no randomness, with
// temperature 0, is answered from the cache unprompted: anyone else may be
// asking again for a different answer. The caller has the last word, in the
// standard header: no-store, no-cache (answer afresh, and keep that), or a
// max-age, which also accepts a repeat whatever the temperature.
func planCache(r *http.Request, req *types.InferenceRequest, opts types.RequestOptimization) cachePlan {
	if !opts.ResponseCache {
		return cachePlan{}
	}
	ttl := time.Duration(opts.ResponseCacheMinutes) * time.Minute
	p := cachePlan{}
	if req.Temperature != nil && *req.Temperature == 0 {
		p = cachePlan{maxAge: ttl, store: true}
	}
	fresh := false
	for _, d := range strings.Split(strings.ToLower(strings.Join(r.Header.Values("Cache-Control"), ",")), ",") {
		d = strings.TrimSpace(d)
		switch secs, isAge := strings.CutPrefix(d, "max-age="); {
		case d == "no-store":
			return cachePlan{}
		case d == "no-cache":
			fresh = true
		case isAge:
			n, err := strconv.Atoi(secs)
			if err != nil || n <= 0 {
				fresh = true
				continue
			}
			p = cachePlan{maxAge: min(ttl, time.Duration(min(n, 1<<30))*time.Second), store: true}
		}
	}
	if fresh {
		p.maxAge = 0
	}
	return p
}
