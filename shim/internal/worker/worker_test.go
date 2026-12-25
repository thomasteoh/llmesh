package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"llmesh/pkg/types"
	"llmesh/shim/internal/backend"
	"llmesh/shim/internal/stats"
)

// The router needs the upstream's status and Retry-After to answer the caller
// properly, and to know that trying again at once is pointless.
func TestUpstreamStatusReachesRouter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(429)
		w.Write([]byte(`{"error":{"message":"Rate limit reached for org-secret"}}`))
	}))
	defer srv.Close()
	for _, format := range []string{"openai", "anthropic"} {
		for _, stream := range []bool{false, true} {
			var sent []any
			req := types.InferenceRequest{ID: "r1", Model: "m", Stream: stream,
				Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}}
			err := Handle(context.Background(), types.JobMsg{Request: req},
				&backend.Spec{Type: "http", URL: srv.URL, Format: format},
				func(v any) error { sent = append(sent, v); return nil }, stats.New())
			if err == nil || len(sent) != 1 {
				t.Fatalf("%s stream=%v: err %v, sent %v", format, stream, err, sent)
			}
			want := types.ErrorMsg{Type: "error", RequestID: "r1", Final: true, Status: 429, RetryAfter: 12,
				Message: "upstream is limiting requests (429)"}
			if sent[0] != any(want) {
				t.Errorf("%s stream=%v: sent %+v, want %+v", format, stream, sent[0], want)
			}
		}
	}
}
