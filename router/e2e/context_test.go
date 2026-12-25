package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

// The context options reach the worker, and what they would save is measured
// while they are off.
func TestE2E_ContextOptions(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	conn := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "m", ContextSize: 100000}})
	waitForModel(t, s.URL, s.APIKey, "m")
	file := strings.Repeat("some words of a file\n", 300)
	call := func(id string) map[string]any {
		return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "read", "arguments": "{}"}}}}
	}
	result := func(id string) map[string]any {
		return map[string]any{"role": "tool", "tool_call_id": id, "content": file}
	}
	body, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{
		map[string]any{"role": "user", "content": "go"}, call("one"), result("one"), call("two"), result("two")}})
	sent := func() []types.Message {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			if resp, err := apiPost(s.URL+"/v1/chat/completions", s.APIKey, body); err == nil {
				resp.Body.Close()
			}
		}()
		for {
			var job types.JobMsg
			if err := conn.ReadJSON(&job); err != nil {
				t.Fatal(err)
			}
			if job.Type == "job" {
				conn.WriteJSON(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID, Delta: "ok", Done: true, FinishReason: "stop"})
				<-done
				return job.Request.Messages
			}
		}
	}
	text := func(m types.Message) (out string) { json.Unmarshal(m.Content, &out); return out }

	if m := sent(); text(m[4]) != file {
		t.Error("changed with the options off")
	}
	if n, prompt, saved := s.API.ContextSample(); n != 1 || prompt == 0 || saved[1] < int64(prompt)/3 || saved[0] != 0 {
		t.Errorf("measured %d requests, %d tokens, %v saved", n, prompt, saved)
	}
	if err := s.State.SetRequestOpt("reqopt.dedup_results", true); err != nil {
		t.Fatal(err)
	}
	if m := sent(); text(m[2]) != file || !strings.Contains(text(m[4]), "tool call one") {
		t.Errorf("repeat sent as %.80q", text(m[4]))
	}
}
