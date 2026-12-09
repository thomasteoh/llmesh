package e2e

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// sameJSON compares JSON ignoring layout: a raw body is re-encoded compactly
// on its way over the WebSocket.
func sameJSON(got json.RawMessage, want string) bool {
	var buf bytes.Buffer
	if json.Compact(&buf, []byte(want)) != nil {
		return false
	}
	return buf.String() == string(got)
}

// nativeEvents is an upstream Anthropic stream with what the router's own
// conversion cannot produce: a thinking signature and a server tool result.
var nativeEvents = []string{
	"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_up\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-up\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"SIG\"}}",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"web_search_tool_result\",\"tool_use_id\":\"s1\",\"content\":[]}}",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"text_delta\",\"text\":\"Summary.\"}}",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}",
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}",
	"event: message_stop\ndata: {\"type\":\"message_stop\"}",
}

// nativeWorker registers model as taking Anthropic bodies verbatim (or not),
// reports each job it gets, and answers with nativeEvents attached to its
// chunks when sendNative is set.
func nativeWorker(t *testing.T, s *testStack, model string, native, sendNative bool, jobs chan<- types.InferenceRequest) {
	info := types.ModelInfo{Name: model, ContextSize: 100000}
	if native {
		info.Native = []string{types.NativeFormatAnthropic}
	}
	conn := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{info})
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
			jobs <- job.Request
			id := job.Request.ID
			chunks := []types.ChunkMsg{
				{Type: "chunk", RequestID: id, ReasoningDelta: "", Native: strings.Join(nativeEvents[:4], "\n\n")},
				{Type: "chunk", RequestID: id, Delta: "Summary.", Native: strings.Join(nativeEvents[4:9], "\n\n")},
				{Type: "chunk", RequestID: id, Done: true, FinishReason: "stop", Native: strings.Join(nativeEvents[9:], "\n\n"),
					Usage: &types.UsageInfo{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}},
			}
			if !sendNative {
				for i := range chunks {
					chunks[i].Native = ""
				}
			}
			for _, c := range chunks {
				b, _ := json.Marshal(c)
				conn.WriteMessage(1, b)
			}
		}
	}()
	waitForModel(t, s.URL, s.APIKey, model)
}

const documentRequest = `{"model":"claude-x","max_tokens":50,"stream":true,
	"messages":[{"role":"user","content":[
		{"type":"document","source":{"type":"text","media_type":"text/plain","data":"report"}},
		{"type":"text","text":"summarise","cache_control":{"type":"ephemeral"}}]}],
	"tools":[{"type":"web_search_20250305","name":"web_search"}]}`

// A request the router cannot convert reaches a native worker as sent, and
// the worker's upstream events reach the caller as they were.
func TestE2E_NativeAnthropicPassthrough(t *testing.T) {
	s := setupTestStack(t)
	jobs := make(chan types.InferenceRequest, 4)
	nativeWorker(t, s, "claude-x", true, true, jobs)

	status, body := postAnthropic(t, s.URL, "/v1/messages", documentRequest,
		map[string]string{"x-api-key": s.APIKey, "anthropic-beta": "a-1, b-2"})
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var job types.InferenceRequest
	select {
	case job = <-jobs:
	case <-time.After(5 * time.Second):
		t.Fatal("no job dispatched")
	}
	if job.Native == nil || !job.Native.Required || len(job.Messages) != 0 {
		t.Fatalf("job = %+v; want the native body only, marked required", job)
	}
	if !sameJSON(job.Native.Body, documentRequest) || strings.Join(job.Native.Beta, ",") != "a-1,b-2" {
		t.Errorf("native body or beta changed: %s %v", job.Native.Body, job.Native.Beta)
	}
	if !strings.HasSuffix(string(body), "\n\n") {
		t.Errorf("stream does not end with an event terminator: %q", body)
	}
	got := strings.Split(strings.TrimSuffix(string(body), "\n\n"), "\n\n")
	if strings.Join(got, "\n\n") != strings.Join(nativeEvents, "\n\n") {
		t.Errorf("caller got:\n%s\nwant the upstream's events:\n%s", body, strings.Join(nativeEvents, "\n\n"))
	}
}

// A convertible request also goes natively to a native worker, so it keeps
// what conversion would drop.
func TestE2E_NativePreferredWhenAvailable(t *testing.T) {
	s := setupTestStack(t)
	jobs := make(chan types.InferenceRequest, 4)
	nativeWorker(t, s, "claude-x", true, true, jobs)
	req := `{"model":"claude-x","max_tokens":5,"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`
	if status, body := postAnthropic(t, s.URL, "/v1/messages", req, map[string]string{"x-api-key": s.APIKey}); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	job := <-jobs
	if job.Native == nil || job.Native.Required || !sameJSON(job.Native.Body, req) || job.Messages != nil {
		t.Errorf("job = %+v; want the caller's body, not required", job)
	}
}

// With no native worker, an unconvertible request is refused with what could
// not be converted, and a convertible one runs converted without its body.
func TestE2E_NativeFallbacks(t *testing.T) {
	s := setupTestStack(t)
	jobs := make(chan types.InferenceRequest, 4)
	nativeWorker(t, s, "claude-x", false, false, jobs)

	status, body := postAnthropic(t, s.URL, "/v1/messages", documentRequest, map[string]string{"x-api-key": s.APIKey})
	if status != 400 || !strings.Contains(string(body), "document") || !strings.Contains(string(body), `"invalid_request_error"`) {
		t.Errorf("unconvertible with no native worker: %d %s", status, body)
	}

	req := `{"model":"claude-x","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`
	if status, body := postAnthropic(t, s.URL, "/v1/messages", req, map[string]string{"x-api-key": s.APIKey}); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	job := <-jobs
	if job.Native != nil || len(job.Messages) != 1 {
		t.Errorf("job = %+v; want converted messages and no native body", job)
	}
}

// A non-streaming native request returns the upstream's body as it was.
func TestE2E_NativeBatchBody(t *testing.T) {
	s := setupTestStack(t)
	upstream := `{"id":"msg_up","type":"message","role":"assistant","model":"claude-up","content":[{"type":"thinking","thinking":"t","signature":"SIG"},{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`
	mockClientSimulator(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "claude-x", Native: []string{types.NativeFormatAnthropic}}},
		func(id string) []types.ChunkMsg {
			return []types.ChunkMsg{{Type: "chunk", RequestID: id, Delta: "ok", Done: true, FinishReason: "stop", NativeBody: json.RawMessage(upstream)}}
		})
	waitForModel(t, s.URL, s.APIKey, "claude-x")
	status, body := postAnthropic(t, s.URL, "/v1/messages", `{"model":"claude-x","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"x-api-key": s.APIKey})
	if status != 200 || string(body) != upstream {
		t.Errorf("got %d %s; want the upstream body", status, body)
	}
}

// Upstream events are taken only from a worker that was sent the caller's
// body; a converting worker cannot put raw events in a caller's stream.
func TestE2E_NativeEventsIgnoredFromConvertingWorker(t *testing.T) {
	s := setupTestStack(t)
	jobs := make(chan types.InferenceRequest, 4)
	nativeWorker(t, s, "claude-x", false, true, jobs)
	status, body := postAnthropic(t, s.URL, "/v1/messages",
		`{"model":"claude-x","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"x-api-key": s.APIKey})
	<-jobs
	if status != 200 || strings.Contains(string(body), "msg_up") || !strings.Contains(string(body), "Summary.") {
		t.Errorf("got %d %s; want the router's own stream, without the worker's raw events", status, body)
	}
}
