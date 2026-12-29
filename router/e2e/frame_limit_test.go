package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/pkg/wsclient"
)

type rvStats struct{ reconnects atomic.Int32 }

func (*rvStats) SetConnected(bool) {}
func (s *rvStats) IncrReconnects() { s.reconnects.Add(1) }
func (*rvStats) IncrActive()       {}
func (*rvStats) DecrActive()       {}
func (*rvStats) IncrDone()         {}
func (*rvStats) IncrError()        {}

type rvModels struct{ ctx int }

func (m rvModels) Models(context.Context) ([]types.ModelInfo, int) {
	return []types.ModelInfo{{Name: "m", ContextSize: m.ctx}}, 4
}

// rvJobs answers at once, except "slow", which generates until cancelled, and
// "huge", whose answer is as large as the shim lets through.
type rvJobs struct {
	slow, seen atomic.Int32
	role       string
}

func (*rvJobs) Try(types.JobMsg, func(any) error) bool { return true }
func (j *rvJobs) Dispatch(ctx context.Context, job types.JobMsg, send func(any) error) error {
	j.seen.Add(1)
	id := job.Request.ID
	p := string(job.Request.Messages[0].Content)
	switch {
	case strings.Contains(p, "slow"):
		j.slow.Add(1)
		for ctx.Err() == nil {
			send(types.ChunkMsg{Type: "chunk", RequestID: id, Delta: "tok "})
			time.Sleep(20 * time.Millisecond)
		}
		return nil
	case strings.Contains(p, "nulltool"):
		if j.seen.Load() == 1 {
			send(types.ChunkMsg{Type: "chunk", RequestID: id, ToolCallsDelta: json.RawMessage(j.role)})
			send(types.ErrorMsg{Type: "error", RequestID: id, Message: "backend died in prefill"})
			return nil
		}
	case strings.Contains(p, "huge"):
		s := strings.Repeat("a", 9<<20)
		b, _ := json.Marshal(map[string]string{"text": s})
		send(types.ChunkMsg{Type: "chunk", RequestID: id, Delta: s, NativeBody: b, Done: true, FinishReason: "stop"})
		return nil
	}
	send(types.ChunkMsg{Type: "chunk", RequestID: id, Delta: "ok", Done: true, FinishReason: "stop"})
	return nil
}

func rvOversize(t *testing.T, prompt string, ctxSize, want int) {
	s := setupTestStack(t)
	defer s.Cleanup()
	st, jobs := &rvStats{}, &rvJobs{}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := wsclient.New(s.URL, s.ClientToken, 4, "t", st, rvModels{ctxSize}, jobs, quiet)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	time.Sleep(300 * time.Millisecond)
	post := func(content string, stream bool) (*http.Response, error) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		body := map[string]any{"model": "m", "stream": stream}
		if desc, ok := strings.CutPrefix(content, "tool:"); ok {
			content = "hi"
			body["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "description": desc}}}
		}
		body["messages"] = []map[string]string{{"role": "user", "content": content}}
		enc.Encode(body)
		t.Logf("request body %d KiB", buf.Len()>>10)
		req, _ := http.NewRequest("POST", s.URL+"/v1/chat/completions", &buf)
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
		req.Header.Set("Content-Type", "application/json")
		return http.DefaultClient.Do(req)
	}
	// Someone else's generation, running on the same worker.
	other := make(chan string, 1)
	go func() {
		resp, err := post("slow", true)
		if err != nil {
			other <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		other <- string(b[max(0, len(b)-160):])
	}()
	for jobs.slow.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	resp, err := post(prompt, false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != want {
		t.Errorf("status %d, want %d", resp.StatusCode, want)
	}
	t.Logf("big request: %d %.200s after %v; jobs seen %d, worker reconnected %d times", resp.StatusCode, b, time.Since(start).Round(time.Millisecond), jobs.seen.Load(), st.reconnects.Load())
	select {
	case tail := <-other:
		t.Errorf("the other caller's stream was ended: %q", tail)
	case <-time.After(500 * time.Millisecond):
		t.Log("the other caller's stream kept going")
	}
	if n := st.reconnects.Load(); n > 0 {
		t.Errorf("one request dropped the worker's connection %d times", n)
	}
}

func TestEscapedPromptOverFrameLimit(t *testing.T) { rvOversize(t, strings.Repeat("<", 3<<20), 0, 200) }
func TestHugeAnswerOverFrameLimit(t *testing.T)    { rvOversize(t, "huge", 0, 502) }

func TestEscapedPromptKnownContext(t *testing.T) {
	rvOversize(t, strings.Repeat("<", 3<<20), 131072, 400)
}

// A role-only chunk whose tool_calls is null (or empty) counts as output, so a
// failure before any real output is not retried.
func TestNullToolCallsStopsRetry(t *testing.T) {
	for _, role := range []string{"", "null", "[]"} {
		s := setupTestStack(t)
		jobs := &rvJobs{role: role}
		c := wsclient.New(s.URL, s.ClientToken, 4, "t", &rvStats{}, rvModels{}, jobs, slog.New(slog.NewTextHandler(io.Discard, nil)))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { c.Run(ctx); close(done) }()
		time.Sleep(200 * time.Millisecond)
		req, _ := http.NewRequest("POST", s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"nulltool"}]}`))
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || jobs.seen.Load() != 2 {
			t.Errorf("tool_calls %q then failure: status %d, attempts %d, %.120s", role, resp.StatusCode, jobs.seen.Load(), b)
		}
		cancel()
		<-done
		s.Cleanup()
	}
}

// The context check counts tools too.
func TestEscapedToolKnownContext(t *testing.T) {
	rvOversize(t, "tool:"+strings.Repeat("<", 3<<20), 131072, 400)
}

// A request too large to send whatever its encoding ends alone.
func TestRequestOverFrameLimit(t *testing.T) {
	rvOversize(t, strings.Repeat("\x01", 3<<20), 0, 413)
}
