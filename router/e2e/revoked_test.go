package e2e

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
)

// Revoking a key stops what it has waiting. Requests of others still run.
func TestRevokedKeyStopsQueuedRequests(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	const other = "sk-testuser-other"
	if err := s.State.AddAPIKey(admin.APIKey{Label: "other", Owner: "testuser", KeyHash: admin.HashSecret(other), Priority: "normal"}); err != nil {
		t.Fatal(err)
	}
	let := make(chan bool)
	jobs := startWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		<-let
		send(types.ChunkMsg{RequestID: id, Delta: "ok", Done: true, FinishReason: "stop"})
	})
	waitForModel(t, s.URL, s.APIKey, "m")

	type answer struct {
		status int
		body   string
	}
	ask := func(key, prompt string) chan answer {
		out := make(chan answer, 1)
		go func() {
			resp, err := apiPost(s.URL+"/v1/chat/completions", key, []byte(`{"model":"m","messages":[{"role":"user","content":"`+prompt+`"}]}`))
			if err != nil {
				out <- answer{0, err.Error()}
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			out <- answer{resp.StatusCode, string(b)}
		}()
		return out
	}
	get := func(what string, c chan answer, status int, holds string) {
		t.Helper()
		select {
		case a := <-c:
			if a.status != status || !strings.Contains(a.body, holds) {
				t.Errorf("%s: %d %s, want %d", what, a.status, a.body, status)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: no answer", what)
		}
	}
	const slots = 4 // of a mock client
	var running []chan answer
	for i := range slots {
		running = append(running, ask(other, fmt.Sprint("running ", i)))
	}
	for end := time.Now().Add(5 * time.Second); jobs.Load() < slots && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	revoked := ask(other, "revoked")
	time.Sleep(100 * time.Millisecond) // it queues first
	kept := ask(s.APIKey, "kept")
	time.Sleep(100 * time.Millisecond)
	if err := s.State.RevokeAPIKey("testuser", admin.HashSecret(other), true); err != nil {
		t.Fatal(err)
	}
	close(let)
	for _, c := range running {
		get("already running", c, 200, "ok")
	}
	get("queued with the revoked key", revoked, 401, "authentication_error")
	get("queued with another key", kept, 200, "ok")
	if n := jobs.Load(); n != slots+1 {
		t.Errorf("the worker was given %d jobs, want %d", n, slots+1)
	}
}
