package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
)

func rvAsk(t *testing.T, s *testStack, path, body string, hdr map[string]string, timeout time.Duration) (int, string, http.Header, error) {
	t.Helper()
	r, _ := http.NewRequest("POST", s.URL+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+s.APIKey)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(r)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header, err
}

// llama.cpp's non-streaming tool_calls have no index; a streamed repeat from the cache needs one.
func TestCachedToolCallStreamedWithoutIndex(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	s.State.SetRequestOpt("reqopt.response_cache", true)
	startWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		send(types.ChunkMsg{RequestID: id, ToolCallsDelta: json.RawMessage(`[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"g","arguments":"{}"}}]`), Done: true, FinishReason: "tool_calls"})
	})
	waitForModel(t, s.URL, s.APIKey, "m")
	body := `{"model":"m","temperature":0,"messages":[{"role":"user","content":"x"}]`
	rvAsk(t, s, "/v1/chat/completions", body+`}`, nil, 5*time.Second)
	_, out, h, _ := rvAsk(t, s, "/v1/chat/completions", body+`,"stream":true}`, nil, 5*time.Second)
	if h.Get("X-Cache") != "HIT" {
		t.Fatal("no hit")
	}
	if !strings.Contains(out, `"index":1,"`) && !strings.Contains(out, `"index":1}`) {
		t.Errorf("tool_calls deltas have no index:\n%s", out)
	}
}

func TestBetaIgnoredByCache(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	s.State.SetRequestOpt("reqopt.response_cache", true)
	jobs := make(chan types.InferenceRequest, 4)
	nativeWorker(t, s, "claude-x", true, true, jobs)
	body := `{"model":"claude-x","temperature":0,"stream":true,"max_tokens":50,"messages":[{"role":"user","content":"x"}]}`
	rvAsk(t, s, "/v1/messages", body, nil, 5*time.Second)
	_, _, h, _ := rvAsk(t, s, "/v1/messages", body, map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14"}, 5*time.Second)
	if h.Get("X-Cache") == "HIT" {
		t.Errorf("request with anthropic-beta answered from the one without; worker ran %d", len(jobs))
	}
}

// A keep-alive before the first upstream event must not switch a native stream to the converted form.
func TestNativeAfterKeepAlive(t *testing.T) {
	for _, ka := range []bool{false, true} {
		s := setupTestStack(t)
		conn := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "c", Native: []string{"anthropic"}}})
		go func() {
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var job types.JobMsg
				if json.Unmarshal(data, &job) != nil || job.Type != "job" {
					continue
				}
				id := job.Request.ID
				var cs []types.ChunkMsg
				if ka {
					cs = append(cs, types.ChunkMsg{}) // what shim's keepAliveInterval sends
				}
				cs = append(cs, types.ChunkMsg{Delta: "Summary.", Native: strings.Join(nativeEvents[:9], "\n\n")},
					types.ChunkMsg{Done: true, FinishReason: "stop", Native: strings.Join(nativeEvents[9:], "\n\n")})
				for _, c := range cs {
					c.Type, c.RequestID = "chunk", id
					b, _ := json.Marshal(c)
					conn.WriteMessage(1, b)
				}
			}
		}()
		waitForModel(t, s.URL, s.APIKey, "c")
		_, out, _, _ := rvAsk(t, s, "/v1/messages", `{"model":"c","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"x"}]}`, nil, 5*time.Second)
		if !strings.Contains(out, "SIG") || !strings.Contains(out, "web_search_tool_result") {
			t.Errorf("keep-alive first=%v: thinking signature and server tool result lost:\n%s", ka, out)
		}
		s.Cleanup()
	}
}

func TestHugeNumberKillsCheckedRequest(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	w := &replies{answers: []string{`{"n":1e1000001}`}}
	w.connect(t, s, s.ClientToken, "m")
	setAlias(t, s, "num", types.AliasBehaviour{Schema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"number","minimum":0}}}`), Check: true}, "m")
	code, out, _, err := rvAsk(t, s, "/v1/chat/completions", `{"model":"num","messages":[{"role":"user","content":"x"}]}`, nil, 5*time.Second)
	if code != 502 {
		t.Errorf("want 502, got %d %q err=%v", code, out, err)
	}
}

// Valid, accepted, but one level too deep to wrap in a job.
func TestTooDeepToSend(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	var n atomic.Int64
	startWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		n.Add(1)
		send(types.ChunkMsg{RequestID: id, Delta: "ok", Done: true, FinishReason: "stop"})
	})
	waitForModel(t, s.URL, s.APIKey, "m")
	d := 9997
	deep := `{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":` + strings.Repeat("[", d+1) + strings.Repeat("]", d+1) + `}`
	at := time.Now()
	code, out, _, err := rvAsk(t, s, "/v1/chat/completions", deep, nil, 8*time.Second)
	t.Logf("deep: %d %.200s err=%v after %v; worker jobs %d", code, out, err, time.Since(at), n.Load())
	if err != nil {
		t.Error("request accepted and never answered")
	}
	code, _, _, err = rvAsk(t, s, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"x"}]}`, nil, 5*time.Second)
	t.Logf("next request: %d %v", code, err)
}
