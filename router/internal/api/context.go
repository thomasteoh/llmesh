package api

import (
	"sync/atomic"

	"llmesh/pkg/types"
	"llmesh/router/internal/reqopt"
)

// sampleEvery is how many requests go by for each one measured.
const sampleEvery = 8

// contextSample adds up what the context options would remove from the
// requests measured, whether they are on or not.
type contextSample struct {
	seen, requests, prompt       atomic.Int64
	cleared, repeated, compacted atomic.Int64
}

// trimContext applies the context options to req and brings its word count up
// to date. A request a worker will get in the caller's own format is left
// alone, since that copy would not be changed.
func (h *Handler) trimContext(req *types.InferenceRequest, opts types.RequestOptimization, window int) {
	if req.Native != nil {
		return
	}
	size := func(s string) int { return types.EstimateTokens(textWords(s), 0) }
	prompt := types.EstimateTokens(req.WordCount, 0)
	if c := &h.contextSample; hasToolResult(req) && c.seen.Add(1)%sampleEvery == 1 {
		// Each on its own, on a copy, so the figures do not depend on which
		// options are on.
		measure := func(o types.RequestOptimization) reqopt.ContextSavings {
			trial := *req
			o.OptimizationTuning = opts.OptimizationTuning
			return reqopt.TrimContext(&trial, o, window, prompt, size)
		}
		c.requests.Add(1)
		c.prompt.Add(int64(prompt))
		c.cleared.Add(int64(measure(types.RequestOptimization{ClearOldResults: true}).Cleared))
		c.repeated.Add(int64(measure(types.RequestOptimization{DedupResults: true}).Repeated))
		c.compacted.Add(int64(measure(types.RequestOptimization{CompactJSON: true}).JSON))
	}
	saved := reqopt.TrimContext(req, opts, window, prompt, size)
	if saved != (reqopt.ContextSavings{}) {
		req.WordCount, _ = analyzeMessages(req)
		apiLogger().Info("api: tool results shortened", "model", req.Model, "tokens_before", prompt,
			"cleared", saved.Cleared, "repeated", saved.Repeated, "json", saved.JSON)
	}
}

func hasToolResult(req *types.InferenceRequest) bool {
	for _, m := range req.Messages {
		if m.Role == "tool" {
			return true
		}
	}
	return false
}

// ContextSample reports how many requests with tool results were measured,
// their prompt tokens, and what clearing, deduplication and JSON compaction
// would have removed, in that order.
func (h *Handler) ContextSample() (requests, prompt int64, saved [3]int64) {
	c := &h.contextSample
	return c.requests.Load(), c.prompt.Load(), [3]int64{c.cleared.Load(), c.repeated.Load(), c.compacted.Load()}
}
