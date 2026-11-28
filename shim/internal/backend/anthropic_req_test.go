package backend

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

func TestBuildAnthropicBody_ConvertsOpenAIShape(t *testing.T) {
	temp := 0.2
	req := &types.InferenceRequest{
		Model:       "claude-x",
		Temperature: &temp,
		Messages: []types.Message{
			{Role: "system", Content: json.RawMessage(`"Be brief."`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]`)},
			{Role: "assistant", Content: json.RawMessage(`"Checking."`), ToolCalls: json.RawMessage(`[
				{"id":"c1","type":"function","function":{"name":"look","arguments":"{\"x\":1}"}},
				{"id":"c2","type":"function","function":{"name":"look","arguments":"not json"}}]`)},
			{Role: "tool", ToolCallID: "c1", Content: json.RawMessage(`"a cat"`)},
			{Role: "tool", ToolCallID: "c2", Content: json.RawMessage(`"a hat"`)},
			{Role: "user", Content: json.RawMessage(`"thanks"`)},
		},
		Tools:      json.RawMessage(`[{"type":"function","function":{"name":"look","description":"inspect","parameters":{"type":"object"}}}]`),
		ToolChoice: json.RawMessage(`"required"`),
		Params: map[string]json.RawMessage{
			"top_k":               json.RawMessage(`5`),
			"parallel_tool_calls": json.RawMessage(`false`),
			"seed":                json.RawMessage(`1`),
		},
	}
	body, err := buildAnthropicBody(req, true)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
		"model": "claude-x", "max_tokens": 4096, "stream": true, "temperature": 0.2, "top_k": 5,
		"system": [{"type":"text","text":"Be brief.","cache_control":{"type":"ephemeral"}}],
		"messages": [
			{"role":"user","content":[
				{"type":"text","text":"what is this?"},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}]},
			{"role":"assistant","content":[
				{"type":"text","text":"Checking."},
				{"type":"tool_use","id":"c1","name":"look","input":{"x":1}},
				{"type":"tool_use","id":"c2","name":"look","input":{}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"c1","content":"a cat"},
				{"type":"tool_result","tool_use_id":"c2","content":"a hat"},
				{"type":"text","text":"thanks","cache_control":{"type":"ephemeral"}}]}
		],
		"tools": [{"name":"look","description":"inspect","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
		"tool_choice": {"type":"any","disable_parallel_tool_use":true}
	}`
	var got, w any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(got)
	ww, _ := json.Marshal(w)
	if string(g) != string(ww) {
		t.Errorf("body:\n got %s\nwant %s", g, ww)
	}
}

func TestBuildOpenAIBody_ForwardsParamsWithoutOverriding(t *testing.T) {
	req := &types.InferenceRequest{
		Model:    "m",
		Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Params: map[string]json.RawMessage{
			"response_format": json.RawMessage(`{"type":"json_object"}`),
			"model":           json.RawMessage(`"other"`),
		},
	}
	body, err := buildOpenAIBody(req, false)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(body, &m)
	if string(m["response_format"]) != `{"type":"json_object"}` {
		t.Errorf("response_format = %s", m["response_format"])
	}
	if string(m["model"]) != `"m"` {
		t.Errorf("model = %s; a param must not replace a field the shim sets", m["model"])
	}
}

func TestOpenAIFinishReason(t *testing.T) {
	for in, want := range map[string]string{
		"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length",
		"tool_use": "tool_calls", "refusal": "content_filter", "": "stop",
	} {
		if got := openAIFinishReason(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestApplyAuth_AnthropicVersion(t *testing.T) {
	r, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	applyAuth(r, &Spec{Format: "anthropic", AuthType: "header", AuthHeader: "x-api-key", AuthValue: "k"})
	if r.Header.Get("anthropic-version") != anthropicVersion || r.Header.Get("x-api-key") != "k" {
		t.Errorf("headers = %v", r.Header)
	}
	r, _ = http.NewRequest(http.MethodPost, "http://x", nil)
	applyAuth(r, &Spec{Format: "openai"})
	if r.Header.Get("anthropic-version") != "" {
		t.Error("anthropic-version sent to an openai upstream")
	}
}

func TestReadAnthropicStream_CacheUsage(t *testing.T) {
	stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":70,\"cache_creation_input_tokens\":20}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	var last Chunk
	if err := readAnthropicStream(strings.NewReader(stream), func(c Chunk) { last = c }); err != nil {
		t.Fatal(err)
	}
	u := last.Usage
	if u == nil || u.PromptTokens != 100 || u.CacheReadTokens != 70 || u.CacheCreationTokens != 20 || u.TotalTokens != 105 {
		t.Errorf("usage = %+v; PromptTokens must include the cached parts", u)
	}
	if last.FinishReason != "stop" {
		t.Errorf("finish = %q", last.FinishReason)
	}
}
