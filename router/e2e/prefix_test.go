package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

// A conversation's next turn goes back to the client that had the last one,
// out of the box.
func TestE2E_ConversationReturnsToItsClient(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	from := func(name string) func(string, func(types.ChunkMsg)) {
		return func(id string, send func(types.ChunkMsg)) {
			send(types.ChunkMsg{RequestID: id, Delta: "from " + name, Done: true, FinishReason: "stop"})
		}
	}
	secondWorker(t, s, "a", "m", from("a"))
	secondWorker(t, s, "b", "m", from("b"))

	ask := func(model string, messages []map[string]string) string {
		body, _ := json.Marshal(map[string]any{"model": model, "messages": messages})
		resp, err := apiPost(s.URL+"/v1/chat/completions", s.APIKey, body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Choices []struct{ Message struct{ Content string } }
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK || len(out.Choices) == 0 {
			t.Fatalf("%d %v", resp.StatusCode, err)
		}
		return out.Choices[0].Message.Content
	}
	system := strings.Repeat("the same long system prompt. ", 200)
	for i := range 8 {
		home := string("ab"[i%2])
		turns := []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": strings.Repeat(fmt.Sprintf("conversation %d. ", i), 400)},
		}
		ask("m@bob/"+home, turns)
		turns = append(turns, map[string]string{"role": "assistant", "content": "ok"}, map[string]string{"role": "user", "content": "and then?"})
		if got := ask("m", turns); got != "from "+home {
			t.Errorf("conversation %d began on %s and went on %s", i, home, got)
		}
	}
}
