package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"llmesh/pkg/types"
)

// slowWorker serves model, calling serve for each job with a send function that
// is safe to use from several goroutines, and waits for the router to list the
// model. It returns the number of jobs so far.
func slowWorker(t *testing.T, s *testStack, model string, serve func(id string, send func(types.ChunkMsg))) *atomic.Int64 {
	t.Helper()
	jobs := startWorker(t, s, model, serve)
	waitForModel(t, s.URL, s.APIKey, model)
	return jobs
}

// startWorker is slowWorker without the wait.
func startWorker(t *testing.T, s *testStack, model string, serve func(id string, send func(types.ChunkMsg))) *atomic.Int64 {
	t.Helper()
	conn := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: model}})
	var mu sync.Mutex
	var jobs atomic.Int64
	send := func(c types.ChunkMsg) {
		c.Type = "chunk"
		b, _ := json.Marshal(c)
		if c.Error != "" { // a worker reports failure in its own message
			b, _ = json.Marshal(types.ErrorMsg{Type: "error", RequestID: c.RequestID, Message: c.Error,
				Status: c.ErrorStatus, RetryAfter: c.RetryAfter, Final: c.FinishReason == "final"})
		}
		mu.Lock()
		defer mu.Unlock()
		conn.WriteMessage(websocket.TextMessage, b)
	}
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var job types.JobMsg
			if json.Unmarshal(data, &job) == nil && job.Type == "job" {
				jobs.Add(1)
				go serve(job.Request.ID, send)
			}
		}
	}()
	return &jobs
}

func postBatch(t *testing.T, s *testStack, model string) (int, string) {
	t.Helper()
	resp, err := apiPost(s.URL+"/v1/chat/completions", s.APIKey,
		[]byte(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A non-streaming request whose worker keeps reporting in runs to the end, once.
// It used to be cancelled at a fixed time and started again from the beginning.
func TestE2E_LongBatchIsNotRestarted(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	s.API.ActivityTimeout = 300 * time.Millisecond
	jobs := slowWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		for range 10 {
			time.Sleep(100 * time.Millisecond)
			send(types.ChunkMsg{RequestID: id})
		}
		send(types.ChunkMsg{RequestID: id, Delta: "worth the wait", Done: true, FinishReason: "stop"})
	})
	code, body := postBatch(t, s, "m")
	if code != http.StatusOK || !strings.Contains(body, "worth the wait") {
		t.Errorf("got %d %s", code, body)
	}
	if n := jobs.Load(); n != 1 {
		t.Errorf("dispatched %d times, want 1", n)
	}
}

// An attempt that uses up the batch timeout is not repeated: it was working all
// along, and another would only do the same work again.
func TestE2E_BatchTimeoutIsNotRetried(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	s.API.BatchTimeout = 300 * time.Millisecond
	jobs := slowWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		for range 30 {
			send(types.ChunkMsg{RequestID: id})
			time.Sleep(50 * time.Millisecond)
		}
	})
	code, body := postBatch(t, s, "m")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "batch_minutes") {
		t.Errorf("got %d %s", code, body)
	}
	if n := jobs.Load(); n != 1 {
		t.Errorf("dispatched %d times, want 1", n)
	}
}

// A worker that goes silent is retried, as before.
func TestE2E_SilentBatchWorkerIsRetried(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	s.API.ActivityTimeout = 200 * time.Millisecond
	var n atomic.Int64
	jobs := slowWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		send(types.ChunkMsg{RequestID: id})
		if n.Add(1) == 2 {
			send(types.ChunkMsg{RequestID: id, Delta: "second try", Done: true, FinishReason: "stop"})
		}
	})
	code, body := postBatch(t, s, "m")
	if code != http.StatusOK || !strings.Contains(body, "second try") || jobs.Load() != 2 {
		t.Errorf("got %d %s after %d dispatches", code, body, jobs.Load())
	}
}

// Shutting down fails a waiting non-streaming request; it used to be answered
// 200 with empty content.
func TestE2E_ShutdownFailsWaitingBatch(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	slowWorker(t, s, "m", func(string, func(types.ChunkMsg)) {
		s.Store.DrainAll("the router is shutting down")
	})
	code, body := postBatch(t, s, "m")
	if code < 500 || !strings.Contains(body, "shutting down") {
		t.Errorf("got %d %s, want an error saying why", code, body)
	}
}

// A request put back in the queue after its worker reported in waits for the
// next worker, however long the activity timeout would have allowed.
func TestE2E_RequeuedRequestWaitsForAWorker(t *testing.T) {
	for _, stream := range []string{"false", "true"} {
		t.Run("stream="+stream, func(t *testing.T) {
			s := setupTestStack(t)
			defer s.Cleanup()
			s.API.ActivityTimeout = 200 * time.Millisecond
			first := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "m"}})
			waitForModel(t, s.URL, s.APIKey, "m")
			go func() {
				for {
					_, data, err := first.ReadMessage()
					if err != nil {
						return
					}
					var job types.JobMsg
					if json.Unmarshal(data, &job) == nil && job.Type == "job" {
						first.WriteJSON(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID})
						time.Sleep(50 * time.Millisecond)
						first.Close()
						time.Sleep(600 * time.Millisecond)
						startWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
							send(types.ChunkMsg{RequestID: id, Delta: "from the second worker", Done: true, FinishReason: "stop"})
						})
						return
					}
				}
			}()
			resp, err := apiPost(s.URL+"/v1/chat/completions", s.APIKey,
				[]byte(`{"model":"m","stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if !strings.Contains(string(b), "from the second worker") {
				t.Errorf("got %d %s", resp.StatusCode, b)
			}
		})
	}
}
