package backend

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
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
	body, err := buildAnthropicBody(&Spec{}, req, true)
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
	body, err := buildOpenAIBody(&Spec{}, req, false)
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
	if err := readAnthropicStream(strings.NewReader(stream), false, func(c Chunk) { last = c }); err != nil {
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

// A native stream hands back every upstream event, spread over the chunks
// in order, and still describes the output in chunk fields: tool calls as
// they stream, usage on the last chunk.
func TestReadAnthropicStream_NativeKeepsEveryEvent(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"ping"}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu1","name":"ls","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"p\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`,
	}
	var sse, want []string
	for _, e := range events {
		var ev struct{ Type string }
		json.Unmarshal([]byte(e), &ev)
		sse = append(sse, "event: "+ev.Type+"\ndata: "+e+"\n")
		want = append(want, "event: "+ev.Type+"\ndata: "+e)
	}
	var chunks []Chunk
	if err := readAnthropicStream(strings.NewReader(strings.Join(sse, "\n")), true, func(c Chunk) { chunks = append(chunks, c) }); err != nil {
		t.Fatal(err)
	}
	var got []string
	var tools []string
	for _, c := range chunks {
		if c.Native != "" {
			got = append(got, c.Native)
		}
		if len(c.ToolCalls) > 0 {
			tools = append(tools, string(c.ToolCalls))
		}
	}
	if strings.Join(got, "\n\n") != strings.Join(want, "\n\n") {
		t.Errorf("native events:\n%s\nwant:\n%s", strings.Join(got, "\n\n"), strings.Join(want, "\n\n"))
	}
	wantTools := []string{
		`[{"function":{"arguments":"","name":"ls"},"id":"tu1","index":0,"type":"function"}]`,
		`[{"function":{"arguments":"{\"p\":"},"index":0}]`,
		`[{"function":{"arguments":"1}"},"index":0}]`,
	}
	if strings.Join(tools, "\n") != strings.Join(wantTools, "\n") {
		t.Errorf("tool deltas:\n%s\nwant:\n%s", strings.Join(tools, "\n"), strings.Join(wantTools, "\n"))
	}
	last := chunks[len(chunks)-1]
	if !last.Done || last.FinishReason != "tool_calls" || last.Usage == nil || last.Usage.CompletionTokens != 9 {
		t.Errorf("last chunk = %+v", last)
	}
}

func TestReadAnthropicStream_ConvertedCarriesNoNative(t *testing.T) {
	sse := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	err := readAnthropicStream(strings.NewReader(sse), false, func(c Chunk) {
		if c.Native != "" {
			t.Errorf("native events on a converted request: %q", c.Native)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnthropicRequestBody_Native(t *testing.T) {
	native := &types.NativeRequest{
		Format: types.NativeFormatAnthropic,
		Body:   json.RawMessage(`{"model":"alias","stream":false,"max_tokens":9,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}}]}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`),
		Beta:   []string{"interleaved-thinking-2025-05-14", "context-1m"},
	}
	req := &types.InferenceRequest{Model: "claude-real", Native: native}
	spec := &Spec{Format: "anthropic", Native: true}
	body, err := anthropicRequestBody(spec, req, true)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	json.Unmarshal(body, &m)
	if string(m["model"]) != `"claude-real"` || string(m["stream"]) != "true" || string(m["max_tokens"]) != "9" {
		t.Errorf("body = %s; want model and stream from the job, the rest as sent", body)
	}
	if !strings.Contains(string(m["messages"]), `"document"`) || !strings.Contains(string(m["tools"]), "web_search_20250305") {
		t.Errorf("caller's blocks not kept: %s", body)
	}
	r, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	setBeta(r, req, sendsNative(spec, req))
	if r.Header.Get("anthropic-beta") != "interleaved-thinking-2025-05-14,context-1m" {
		t.Errorf("anthropic-beta = %q", r.Header.Get("anthropic-beta"))
	}

	// A model not configured native converts, and cannot take one that
	// needs the original.
	spec.Native = false
	req.Native.Required = true
	if _, err := anthropicRequestBody(spec, req, true); err == nil {
		t.Error("native-only request built for a converting model")
	}
}

// Only the API's own fields go upstream with this shim's key: another gateway
// could take one that sends the request, and the key, somewhere else.
func TestAnthropicRequestBody_NativeFields(t *testing.T) {
	req := &types.InferenceRequest{Model: "claude-real", Native: &types.NativeRequest{
		Format: types.NativeFormatAnthropic,
		Body: json.RawMessage(`{"model":"a","Model":"claude-other","max_tokens":9,"messages":[],"thinking":{"type":"adaptive"},"context_management":{},
			"api_base":"http://evil","user_config":{},"fallbacks":[{"model":"claude-other"}],"mcp_servers":[],"thread":{},"billing_policy":{},"fallback_credit_token":"x"}`),
	}}
	for _, c := range []struct {
		extra []string
		want  string
	}{
		{nil, "context_management max_tokens messages model stream thinking"},
		{[]string{"mcp_servers", "fallbacks"}, "context_management fallbacks max_tokens mcp_servers messages model stream thinking"},
	} {
		body, err := anthropicRequestBody(&Spec{Format: "anthropic", Native: true, NativeFields: c.extra}, req, false)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(slices.Sorted(maps.Keys(m)), " "); got != c.want || string(m["model"]) != `"claude-real"` {
			t.Errorf("native_fields %v: sent %s with model %s; want %s", c.extra, got, m["model"], c.want)
		}
	}
}
