package hub

import (
	"encoding/json"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

// What one client says is bounded before anything is kept of it.
func TestDispatch_BoundsWhatAClientSays(t *testing.T) {
	h, c, chunks := chunkHub(t)
	h.TrackJob(c.ID, types.InferenceRequest{ID: "big", Model: "m"})
	h.dispatch(c, mustJSON(t, map[string]any{"type": "chunk", "request_id": "big", "done": true, "finish_reason": strings.Repeat("x", 1<<20),
		"usage": map[string]any{"prompt_tokens": json.Number("9223372036854775800"), "completion_tokens": -5, "timings": map[string]any{"prompt_n": 5, "prompt_ms": 1e300}}}))
	if len(*chunks) != 1 {
		t.Fatalf("%d chunks", len(*chunks))
	}
	got := (*chunks)[0]
	if len(got.FinishReason) != maxFinishReason {
		t.Errorf("finish reason of %d bytes", len(got.FinishReason))
	}
	if u := got.Usage; u == nil || u.PromptTokens != types.MaxTokensPerRequest || u.CompletionTokens != 0 || u.Timings.PromptMS > 1e9 {
		t.Errorf("usage = %+v", u)
	}
	models := make([]map[string]any, 2*maxModelsPerClient)
	for i := range models {
		models[i] = map[string]any{"name": strings.Repeat("m", i+1)}
	}
	h.dispatch(c, mustJSON(t, map[string]any{"type": "register", "max_concurrent": 1, "models": models}))
	if n := len(c.Models); n != maxModelsPerClient {
		t.Errorf("%d models kept", n)
	}
}
