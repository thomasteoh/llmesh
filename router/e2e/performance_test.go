package e2e

import (
	"net/http"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// A request reaches the log through the whole router, under the name it asked
// for and the client that served it.
func TestE2E_RequestLog(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	log := &attemptSpy{got: make(chan types.Attempt, 4)}
	log.next, s.Hub.Attempts = s.Hub.Attempts, log
	slowWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		send(types.ChunkMsg{Type: "chunk", RequestID: id, Delta: "ok", Done: true, FinishReason: "stop", Usage: &types.UsageInfo{PromptTokens: 12, CompletionTokens: 3}})
	})
	if code, body := chat(t, s, s.APIKey, `"model":"any"`); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	select {
	case a := <-log.got:
		if a.Outcome != types.OutcomeOK || a.Model != "m" || a.Requested != "any" || a.Client == "" || a.PromptTokens != 12 || a.CompletionTokens != 3 || a.Finish != "stop" || a.Number != 1 || a.Running != 1 {
			t.Errorf("got %+v", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing recorded")
	}
}

type attemptSpy struct {
	next interface{ RecordAttempt(types.Attempt) }
	got  chan types.Attempt
}

func (l *attemptSpy) RecordAttempt(a types.Attempt) { l.next.RecordAttempt(a); l.got <- a }
