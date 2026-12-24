package e2e

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// max_tokens is a ceiling, not a reservation: a backend whose context is
// smaller stops when it is full. Agents routinely send 32000, so counting it
// against the context window would refuse them on every smaller model.
func TestE2E_MaxTokensAboveContextIsServed(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	conn := mockClientSimulator(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "small", ContextSize: 8192}},
		func(id string) []types.ChunkMsg {
			return []types.ChunkMsg{{Type: "chunk", RequestID: id, Delta: "ok", Done: true, FinishReason: "stop"}}
		})
	defer conn.Close()
	waitForModel(t, s.URL, s.APIKey, "small")

	post := func(prompt string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"small","max_tokens":32000,"messages":[{"role":"user","content":"`+prompt+`"}]}`))
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
		// The scheduler leaves a request no client fits in the queue, so a
		// wrong estimate there shows as no answer.
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := post("hello there"); code != http.StatusOK {
		t.Errorf("short prompt with a large max_tokens: %d %s", code, body)
	}
	if code, body := post(strings.Repeat("word ", 20000)); code != http.StatusBadRequest || !strings.Contains(body, "context_length_exceeded") {
		t.Errorf("prompt larger than the context: %d %s", code, body)
	}
}
