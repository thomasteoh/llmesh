package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

func request(params map[string]json.RawMessage) *types.InferenceRequest {
	return &types.InferenceRequest{ID: "r1", Model: "m", MaxTokens: 50, Params: params,
		Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}}
}

func decode(t *testing.T, body []byte, err error) map[string]json.RawMessage {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// OpenAI refuses settings it does not know, and max_tokens for its reasoning
// models; local servers take the extra settings and may know only max_tokens.
func TestOpenAIBodySuitsTheServer(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name  string
		spec  Spec
		limit string
		extra bool
	}{
		{"openai", Spec{URL: "https://api.openai.com/v1"}, "max_completion_tokens", false},
		{"openai eu", Spec{URL: "https://eu.api.openai.com"}, "max_completion_tokens", false},
		{"other", Spec{URL: "http://localhost:11434"}, "max_tokens", true},
		{"set by config", Spec{URL: "https://api.openai.com", MaxTokensField: "max_tokens", ExtraParams: &yes}, "max_tokens", true},
	} {
		body, err := buildOpenAIBody(&tc.spec, request(map[string]json.RawMessage{
			"top_k": json.RawMessage(`5`), "chat_template_kwargs": json.RawMessage(`{}`), "seed": json.RawMessage(`7`)}), false)
		m := decode(t, body, err)
		if string(m[tc.limit]) != "50" || (m["max_tokens"] != nil) == (m["max_completion_tokens"] != nil) {
			t.Errorf("%s: want the limit only as %s: %s", tc.name, tc.limit, body)
		}
		if (m["top_k"] != nil) != tc.extra || (m["chat_template_kwargs"] != nil) != tc.extra || string(m["seed"]) != "7" {
			t.Errorf("%s: want extra settings sent = %v: %s", tc.name, tc.extra, body)
		}
	}
}

func TestAnthropicBodyKeepsSchemaAndTokenDefault(t *testing.T) {
	req := request(map[string]json.RawMessage{"response_format": json.RawMessage(
		`{"type":"json_schema","json_schema":{"name":"x","strict":true,"schema":{"type":"object"}}}`)})
	req.MaxTokens = 0
	body, err := buildAnthropicBody(&Spec{DefaultMaxTokens: 9000}, req, false)
	m := decode(t, body, err)
	if string(m["output_config"]) != `{"format":{"schema":{"type":"object"},"type":"json_schema"}}` {
		t.Errorf("output_config = %s", m["output_config"])
	}
	if string(m["max_tokens"]) != "9000" {
		t.Errorf("max_tokens = %s, want the configured default", m["max_tokens"])
	}
	body, err = buildAnthropicBody(&Spec{}, request(map[string]json.RawMessage{
		"response_format": json.RawMessage(`{"type":"json_object"}`), "seed": json.RawMessage(`1`)}), false)
	if m = decode(t, body, err); m["output_config"] != nil || m["seed"] != nil || string(m["max_tokens"]) != "50" {
		t.Errorf("unsupported settings sent: %s", body)
	}
}

func TestOpenAIUsageIsKept(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":8}}`
	want := types.UsageInfo{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, CacheReadTokens: 8}
	res, err := parseOpenAIBatch([]byte(`{"choices":[{"message":{"content":"x"}}],` + usage + `}`))
	if err != nil || res.Usage == nil || *res.Usage != want {
		t.Errorf("batch: usage %+v, err %v", res.Usage, err)
	}
	// No space after the colon: the event stream format allows it.
	got := streamChunks(t, readOpenAIStream, `data:{"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}]}`+"\n\n"+
		`data:{"choices":[],`+usage+"}\n\ndata:[DONE]\n")
	if last := got[len(got)-1]; last.Usage == nil || *last.Usage != want {
		t.Errorf("stream: usage %+v", last.Usage)
	}
}

// A failure after the 200 is an event in the stream. Skipping it left only
// "ended before completion", or a cut-off answer passed off as whole.
func TestStreamErrorEventsAreErrors(t *testing.T) {
	anthropic := func(native bool) func(io.Reader, ChunkFunc) error {
		return func(r io.Reader, fn ChunkFunc) error { return readAnthropicStream(r, native, fn) }
	}
	const overloaded = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	for name, tc := range map[string]struct {
		read   func(io.Reader, ChunkFunc) error
		body   string
		status int
	}{
		"openai": {readOpenAIStream, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n" +
			"data: {\"error\":{\"code\":500,\"message\":\"Overloaded\"}}\n\ndata: [DONE]\n\n", 500},
		"anthropic":        {anthropic(false), overloaded, 529},
		"anthropic native": {anthropic(true), overloaded, 529},
	} {
		done := false
		err := tc.read(strings.NewReader(tc.body), func(c Chunk) { done = done || c.Done })
		var e *upstream.Error
		if !errors.As(err, &e) || e.Status != tc.status || e.Message != "Overloaded" || done {
			t.Errorf("%s: err %v, done %v", name, err, done)
		}
	}
}

// A stream is given up on when it goes quiet, not for being long.
func TestStreamTimeouts(t *testing.T) {
	stall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 8 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
		if strings.HasPrefix(r.URL.Path, "/stall") {
			select {
			case <-stall:
			case <-r.Context().Done():
			}
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	defer close(stall)
	for _, tc := range []struct {
		path        string
		total, idle time.Duration
		want        string
	}{
		{"/ok", time.Minute, 300 * time.Millisecond, ""},
		{"/stall", time.Minute, 300 * time.Millisecond, "sent nothing for"},
		{"/ok", 150 * time.Millisecond, time.Minute, "did not finish within"},
	} {
		start := time.Now()
		err := RunStream(context.Background(), &Spec{Type: "http", Format: "openai", URL: srv.URL + tc.path,
			Timeout: tc.total, IdleTimeout: tc.idle}, request(nil), func(Chunk) {})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s total %v idle %v: err %v, want %q", tc.path, tc.total, tc.idle, err, tc.want)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", tc.path, d)
		}
	}
}

func TestCommandBatchKeepsUsageAndReasoning(t *testing.T) {
	res, err := RunBatch(context.Background(), &Spec{Type: "command", Command: `cat >/dev/null; echo '{"content":"a","reasoning_content":"r","usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}'`}, request(nil))
	if err != nil || res.Content != "a" || res.Reasoning != "r" || res.Usage == nil || res.Usage.TotalTokens != 7 {
		t.Errorf("got %+v, err %v", res, err)
	}
}

// Killing only the shell leaves the rest of a pipeline running and holding
// stdout open, so the job kept its slot until the pipeline ended by itself.
func TestCancelEndsWholePipeline(t *testing.T) {
	for _, stream := range []bool{false, true} {
		mark := filepath.Join(t.TempDir(), "survived")
		spec := &Spec{Type: "command", Command: fmt.Sprintf(`(sleep 3; touch %s) | cat`, mark)}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		start := time.Now()
		var err error
		if stream {
			err = RunStream(ctx, spec, request(nil), func(Chunk) {})
		} else {
			_, err = RunBatch(ctx, spec, request(nil))
		}
		cancel()
		if d := time.Since(start); err == nil || d > 2*time.Second {
			t.Errorf("stream=%v: returned after %v with err %v", stream, d, err)
		}
		time.Sleep(3200*time.Millisecond - time.Since(start))
		if _, err := os.Stat(mark); err == nil {
			t.Errorf("stream=%v: the pipeline went on running after the job was cancelled", stream)
		}
	}
}
