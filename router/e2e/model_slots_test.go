package e2e

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// A model's own limit, as the worker registers it, holds over the wire.
func TestE2E_ModelSlotLimit(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	conn := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "solo", MaxConcurrent: 1}})
	waitForModel(t, s.URL, s.APIKey, "solo")
	var running, most atomic.Int64
	var mu sync.Mutex
	go func() {
		for {
			var job types.JobMsg
			if conn.ReadJSON(&job) != nil {
				return
			}
			if job.Type != "job" {
				continue
			}
			go func() {
				if n := running.Add(1); n > most.Load() {
					most.Store(n)
				}
				time.Sleep(100 * time.Millisecond)
				running.Add(-1)
				mu.Lock()
				defer mu.Unlock()
				conn.WriteJSON(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID, Delta: "ok", Done: true, FinishReason: "stop"})
			}()
		}
	}()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if code, body := chat(t, s, s.APIKey, `"model":"solo"`); code != http.StatusOK {
				t.Errorf("%d %s", code, body)
			}
		})
	}
	wg.Wait()
	if most.Load() != 1 {
		t.Errorf("%d ran at once, want 1", most.Load())
	}
}
