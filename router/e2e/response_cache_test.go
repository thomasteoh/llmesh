package e2e

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
)

func TestE2E_ResponseCache(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	if err := s.State.SetRequestOpt("reqopt.response_cache", true); err != nil {
		t.Fatal(err)
	}
	n := 0
	jobs := startWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		n++
		send(types.ChunkMsg{RequestID: id, ReasoningDelta: "thinking"})
		send(types.ChunkMsg{RequestID: id, Delta: fmt.Sprintf("answer %d", n)})
		send(types.ChunkMsg{RequestID: id, Done: true, FinishReason: "stop", Usage: &types.UsageInfo{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7}})
	})
	waitForModel(t, s.URL, s.APIKey, "m")
	otherKey := "sk-other"
	if err := s.State.AddAPIKey(admin.APIKey{Label: "k", Owner: "carol", KeyHash: admin.HashSecret(otherKey), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	ask := func(key, path, body, control string) (answer, cache string) {
		t.Helper()
		r, _ := http.NewRequest("POST", s.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		if control != "" {
			r.Header.Set("Cache-Control", control)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
		i := strings.Index(string(b), "answer ")
		if i < 0 {
			t.Fatalf("no answer in %s", b)
		}
		return string(b)[i : i+8], resp.Header.Get("X-Cache")
	}
	const chatPath = "/v1/chat/completions"
	body := func(extra string) string {
		return `{"model":"m","messages":[{"role":"user","content":"hi"}]` + extra + `}`
	}
	cold := body(`,"temperature":0`)
	steps := []struct {
		name, key, path, body, control string
		answer, cache                  string
	}{
		{"first", s.APIKey, chatPath, cold, "", "answer 1", "MISS"},
		{"repeat", s.APIKey, chatPath, cold, "", "answer 1", "HIT"},
		{"repeat, streamed", s.APIKey, chatPath, body(`,"temperature":0,"stream":true`), "", "answer 1", "HIT"},
		{"another user", otherKey, chatPath, cold, "", "answer 2", "MISS"},
		{"refresh", s.APIKey, chatPath, cold, "no-cache", "answer 3", "MISS"},
		{"after refresh", s.APIKey, chatPath, cold, "", "answer 3", "HIT"},
		{"opted out", s.APIKey, chatPath, cold, "no-store", "answer 4", ""},
		{"random by default", s.APIKey, chatPath, body(""), "", "answer 5", ""},
		{"random, asked for", s.APIKey, chatPath, body(""), "max-age=60", "answer 6", "MISS"},
		{"random, asked for again", s.APIKey, chatPath, body(""), "max-age=60", "answer 6", "HIT"},
		{"different prompt", s.APIKey, chatPath, strings.Replace(cold, "hi", "ho", 1), "", "answer 7", "MISS"},
	}
	for _, st := range steps {
		if a, c := ask(st.key, st.path, st.body, st.control); a != st.answer || c != st.cache {
			t.Errorf("%s: %q %q, want %q %q", st.name, a, c, st.answer, st.cache)
		}
	}
	if jobs.Load() != 7 {
		t.Errorf("the worker ran %d requests, want 7", jobs.Load())
	}
	// A repeat uses no tokens.
	if rows := s.Stats.ByModel(); len(rows) != 1 || rows[0].PromptTokens != 7*5 {
		t.Errorf("tokens counted: %+v, want 35 prompt tokens", rows)
	}
	// Switched off, nothing is repeated.
	if err := s.State.SetRequestOpt("reqopt.response_cache", false); err != nil {
		t.Fatal(err)
	}
	if a, c := ask(s.APIKey, chatPath, cold, ""); a != "answer 8" || c != "" {
		t.Errorf("switched off: %q %q", a, c)
	}
}
