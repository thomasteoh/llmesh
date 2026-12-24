package translate

import (
	"encoding/json"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

const cutOffCall = `[{"index":0,"id":"c1","function":{"name":"write","arguments":"{\"path\":\"a"}}]`

// Running out of tokens inside a tool call must not look like a call to run.
func TestTruncatedToolCall(t *testing.T) {
	s := NewAnthropicStreamer("r", "m")
	s.Delta(types.ChunkMsg{ToolCallsDelta: json.RawMessage(cutOffCall)})
	if out := strings.Join(s.Done("length", nil), "\n"); !strings.Contains(out, `"stop_reason":"max_tokens"`) {
		t.Errorf("anthropic stream: %s", out)
	}

	resp := AnthropicFullResponse("r", "m", "", "", "length", json.RawMessage(cutOffCall), nil)
	if resp["stop_reason"] != "max_tokens" {
		t.Errorf("anthropic batch stop_reason = %v", resp["stop_reason"])
	}
	if _, err := json.Marshal(resp); err != nil {
		t.Errorf("anthropic batch response cannot be sent: %v", err)
	}

	rs := NewResponsesStreamer("r", "m")
	rs.Delta(types.ChunkMsg{ToolCallsDelta: json.RawMessage(cutOffCall)})
	for _, ev := range rs.Done("length", nil) {
		if strings.Contains(ev, `"function_call"`) && !strings.Contains(ev, `"status":"incomplete","type":"function_call"`) {
			t.Errorf("cut-off call not marked incomplete: %s", ev)
		}
	}

	// A complete call still reads as one, whatever the backend's reason.
	if got := AnthropicFullResponse("r", "m", "", "", "stop", json.RawMessage(`[{"id":"c","function":{"name":"f","arguments":"{}"}}]`), nil)["stop_reason"]; got != "tool_use" {
		t.Errorf("complete call: stop_reason = %v", got)
	}
}

// Anthropic's SDKs read usage without checking that it is there.
func TestAnthropicUsageAlwaysPresent(t *testing.T) {
	out := NewAnthropicStreamer("r", "m").Done("stop", nil)
	_, ev := parseSSE(t, out[len(out)-2])
	if u, _ := ev["usage"].(map[string]any); u["output_tokens"] != float64(0) {
		t.Errorf("message_delta usage = %v", ev["usage"])
	}
	if _, ok := AnthropicFullResponse("r", "m", "x", "", "stop", nil, nil)["usage"]; !ok {
		t.Error("batch response has no usage")
	}
}

// Text and reasoning that resume after a tool call are items of their own.
func TestResponsesStreamer_ResumesAfterToolCall(t *testing.T) {
	s := NewResponsesStreamer("r", "m")
	call := func(i string) types.ChunkMsg {
		return types.ChunkMsg{ToolCallsDelta: json.RawMessage(`[{"index":` + i + `,"id":"c` + i + `","function":{"name":"f","arguments":"{}"}}]`)}
	}
	s.Delta(types.ChunkMsg{ReasoningDelta: "think1"})
	s.Delta(types.ChunkMsg{Delta: "first"})
	s.Delta(call("0"))
	s.Delta(types.ChunkMsg{ReasoningDelta: "think2"})
	s.Delta(call("1"))
	s.Delta(types.ChunkMsg{Delta: "second"})
	out := s.Done("stop", nil)
	_, ev := parseSSE(t, out[len(out)-1])
	ids := map[string]bool{}
	var texts []string
	for _, it := range ev["response"].(map[string]any)["output"].([]any) {
		item := it.(map[string]any)
		id := item["id"].(string)
		if ids[id] {
			t.Errorf("id %s used twice", id)
		}
		ids[id] = true
		if c, ok := item["content"].([]any); ok {
			texts = append(texts, c[0].(map[string]any)["text"].(string))
		}
	}
	if got := strings.Join(texts, "|"); got != "think1|first|think2|second" {
		t.Errorf("item texts = %s", got)
	}
}

func TestOpenAIStreamer_RoleOnFirstChunkOnly(t *testing.T) {
	s := NewOpenAIStreamer("r", "m")
	if first := s.Chunk(types.ChunkMsg{Delta: "a"}); !strings.Contains(first, `"role":"assistant"`) {
		t.Errorf("first chunk has no role: %s", first)
	}
	if second := s.Chunk(types.ChunkMsg{Delta: "b"}); strings.Contains(second, "role") {
		t.Errorf("role repeated: %s", second)
	}
}

// Earlier turns' reasoning reaches the backend whichever API it came through.
func TestInbound_KeepsReasoning(t *testing.T) {
	cases := map[string]func() (*types.InferenceRequest, error){
		"openai": func() (*types.InferenceRequest, error) {
			return OpenAIInbound([]byte(`{"model":"m","messages":[{"role":"assistant","content":"","reasoning_content":"plan","tool_calls":[]}]}`))
		},
		"anthropic": func() (*types.InferenceRequest, error) {
			return AnthropicInbound([]byte(`{"model":"m","messages":[{"role":"assistant","content":[
				{"type":"thinking","thinking":"plan","signature":""},{"type":"redacted_thinking","data":"x"},
				{"type":"tool_use","id":"t","name":"f","input":{}}]}]}`))
		},
		"responses message": func() (*types.InferenceRequest, error) {
			return ResponsesInbound([]byte(`{"model":"m","input":[
				{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"plan"}]},
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`))
		},
		"responses call": func() (*types.InferenceRequest, error) {
			return ResponsesInbound([]byte(`{"model":"m","input":[
				{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"plan"}]},
				{"type":"function_call","call_id":"c","name":"f","arguments":"{}"}]}`))
		},
	}
	for name, in := range cases {
		req, err := in()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(req.Messages) != 1 || req.Messages[0].ReasoningContent != "plan" {
			t.Errorf("%s: messages = %+v", name, req.Messages)
		}
	}
}

func TestAnthropicInbound_OutputFormatAndToolErrors(t *testing.T) {
	const schema = `{"type":"json_schema","schema":{"type":"object"}}`
	for _, field := range []string{`"output_config":{"effort":"low","format":` + schema + `}`, `"output_format":` + schema} {
		req, err := AnthropicInbound([]byte(`{"model":"m",` + field + `,"messages":[{"role":"user","content":"x"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, "response_format", req.Params["response_format"],
			`{"type":"json_schema","json_schema":{"name":"response","schema":{"type":"object"}}}`)
	}
	// llama.cpp answers 400 to a response format together with tools.
	req, err := AnthropicInbound([]byte(`{"model":"m","output_config":{"format":` + schema + `},"tools":[{"name":"f"}],"messages":[]}`))
	if err != nil || req.Params["response_format"] != nil {
		t.Errorf("with tools: %v, %v", req, err)
	}

	req, err = AnthropicInbound([]byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"a","is_error":true,"content":"no such file"},
		{"type":"tool_result","tool_use_id":"b","is_error":true,"content":"Error: denied"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	wantJSON(t, "failed result", req.Messages[0].Content, `"Error: no such file"`)
	wantJSON(t, "result already saying so", req.Messages[1].Content, `"Error: denied"`)
}

func BenchmarkOpenAIChunk(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		OpenAISSEChunk("0b7c0f0e-aaaa-bbbb-cccc-1234567890ab", "model", types.ChunkMsg{Delta: " token"})
	}
}

func BenchmarkAnthropicDelta(b *testing.B) {
	b.ReportAllocs()
	s := NewAnthropicStreamer("r", "m")
	for i := 0; i < b.N; i++ {
		s.Delta(types.ChunkMsg{Delta: " token"})
	}
}

func BenchmarkResponsesDelta(b *testing.B) {
	b.ReportAllocs()
	s := NewResponsesStreamer("r", "m")
	for i := 0; i < b.N; i++ {
		s.Delta(types.ChunkMsg{Delta: " token"})
	}
}

// A tool call writing a large file: 20,000 argument fragments.
func BenchmarkToolArguments(b *testing.B) {
	b.ReportAllocs()
	open := json.RawMessage(`[{"index":0,"id":"c","function":{"name":"f","arguments":""}}]`)
	frag := json.RawMessage(`[{"index":0,"function":{"arguments":"abcd"}}]`)
	for i := 0; i < b.N; i++ {
		s := NewAnthropicStreamer("r", "m")
		s.Delta(types.ChunkMsg{ToolCallsDelta: open})
		for k := 0; k < 20000; k++ {
			s.Delta(types.ChunkMsg{ToolCallsDelta: frag})
		}
	}
}
