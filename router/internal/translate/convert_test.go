package translate

import (
	"encoding/json"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

// wantJSON fails unless got and want decode to the same JSON value.
func wantJSON(t *testing.T, what string, got json.RawMessage, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Errorf("%s: not valid JSON: %s", what, got)
		return
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: bad want: %v", what, err)
	}
	if !jsonEqual(g, w) {
		t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

func TestOpenAIInbound_ParamsAndNewerFields(t *testing.T) {
	body := `{
		"model": "m",
		"messages": [{"role": "developer", "content": "be terse"}, {"role": "user", "content": "hi"}],
		"max_completion_tokens": 64,
		"response_format": {"type": "json_object"},
		"seed": 7,
		"top_k": 20,
		"chat_template": "{{ evil }}",
		"cache_prompt": false,
		"stream_options": {"include_usage": false},
		"logprobs": true,
		"frequency_penalty": null
	}`
	req, err := OpenAIInbound([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if req.MaxTokens != 64 {
		t.Errorf("MaxTokens = %d, want max_completion_tokens 64", req.MaxTokens)
	}
	if req.Messages[0].Role != "system" {
		t.Errorf("developer role = %q, want system", req.Messages[0].Role)
	}
	want := map[string]string{"response_format": `{"type":"json_object"}`, "seed": "7", "top_k": "20"}
	if len(req.Params) != len(want) {
		t.Errorf("Params = %v, want only %v", req.Params, want)
	}
	for k, v := range want {
		wantJSON(t, k, req.Params[k], v)
	}

	// max_tokens wins when both are sent.
	req, _ = OpenAIInbound([]byte(`{"model":"m","messages":[],"max_tokens":5,"max_completion_tokens":9}`))
	if req.MaxTokens != 5 {
		t.Errorf("MaxTokens = %d, want 5", req.MaxTokens)
	}
}

func TestAnthropicInbound_AgentConversation(t *testing.T) {
	// Shaped like what Claude Code sends: system blocks, multi-block user
	// turns, thinking, parallel tool calls, results with an image, and a
	// trailing text block after the results.
	body := `{
		"model": "m", "max_tokens": 100, "top_k": 40,
		"system": [{"type":"text","text":"You are an agent.","cache_control":{"type":"ephemeral"}},{"type":"text","text":"Be careful."}],
		"messages": [
			{"role":"user","content":[{"type":"text","text":"<reminder>"},{"type":"text","text":"list files","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"I should look.","signature":"sig"},
				{"type":"text","text":"Looking."},
				{"type":"tool_use","id":"t1","name":"ls","input":{}},
				{"type":"tool_use","id":"t2","name":"shot","input":{"x":1}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"a.go"},{"type":"text","text":"b.go"}]},
				{"type":"tool_result","tool_use_id":"t2","is_error":false,"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}]},
				{"type":"text","text":"now what?"}
			]}
		],
		"tools": [{"name":"ls","input_schema":{"type":"object"}},{"name":"shot","description":"screenshot"}],
		"tool_choice": {"type":"any","disable_parallel_tool_use":true}
	}`
	req, err := AnthropicInbound([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	roles := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		roles[i] = m.Role
	}
	if got := strings.Join(roles, ","); got != "system,user,assistant,tool,tool,user" {
		t.Fatalf("roles = %s", got)
	}
	m := req.Messages
	wantJSON(t, "system", m[0].Content, `"You are an agent.\nBe careful."`)
	wantJSON(t, "user text", m[1].Content, `"<reminder>\nlist files"`)
	wantJSON(t, "assistant text", m[2].Content, `"Looking."`)
	wantJSON(t, "assistant calls", m[2].ToolCalls, `[
		{"id":"t1","type":"function","function":{"name":"ls","arguments":"{}"}},
		{"id":"t2","type":"function","function":{"name":"shot","arguments":"{\"x\":1}"}}]`)
	if m[3].ToolCallID != "t1" || m[4].ToolCallID != "t2" {
		t.Errorf("tool_call_ids = %q, %q", m[3].ToolCallID, m[4].ToolCallID)
	}
	wantJSON(t, "t1 result", m[3].Content, `"a.go\nb.go"`)
	wantJSON(t, "t2 result", m[4].Content, `""`)
	// The image a tool returned, then the user's text, follow the results.
	wantJSON(t, "follow-up user", m[5].Content, `[
		{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}},
		{"type":"text","text":"now what?"}]`)

	wantJSON(t, "tools", req.Tools, `[
		{"type":"function","function":{"name":"ls","parameters":{"type":"object"}}},
		{"type":"function","function":{"name":"shot","description":"screenshot","parameters":{"type":"object","properties":{}}}}]`)
	wantJSON(t, "tool_choice", req.ToolChoice, `"required"`)
	wantJSON(t, "parallel_tool_calls", req.Params["parallel_tool_calls"], `false`)
	wantJSON(t, "top_k", req.Params["top_k"], `40`)
}

func TestAnthropicInbound_ToolChoice(t *testing.T) {
	cases := map[string]string{
		`{"type":"auto"}`:             `"auto"`,
		`{"type":"none"}`:             `"none"`,
		`{"type":"tool","name":"ls"}`: `{"type":"function","function":{"name":"ls"}}`,
	}
	for in, want := range cases {
		req, err := AnthropicInbound([]byte(`{"model":"m","max_tokens":1,"messages":[],"tool_choice":` + in + `}`))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		wantJSON(t, in, req.ToolChoice, want)
	}
}

func TestAnthropicInbound_RejectsWhatCannotBeConverted(t *testing.T) {
	cases := map[string]string{
		"server tool":      `{"model":"m","max_tokens":1,"messages":[],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
		"document block":   `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"x"}}]}]}`,
		"file image":       `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"f"}}]}]}`,
		"tool_use by user": `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"tool_use","id":"x","name":"y","input":{}}]}]}`,
	}
	for name, body := range cases {
		if _, err := AnthropicInbound([]byte(body)); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
}

func TestResponsesInbound_CodexStyleConversation(t *testing.T) {
	body := `{
		"model": "m",
		"instructions": "You are a coding agent.",
		"input": [
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"env: linux"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"run ls"},{"type":"input_image","image_url":"https://x/y.png"}]},
			{"type":"reasoning","id":"rs_1","summary":[]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Running."}]},
			{"type":"function_call","call_id":"c1","name":"shell","arguments":"{\"cmd\":\"ls\"}"},
			{"type":"function_call","call_id":"c2","name":"shell","arguments":"{\"cmd\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"c1","output":"a.go"},
			{"type":"function_call_output","call_id":"c2","output":[{"type":"input_text","text":"/src"}]}
		],
		"tools": [{"type":"function","name":"shell","description":"run","parameters":{"type":"object"},"strict":false}],
		"tool_choice": {"type":"function","name":"shell"},
		"parallel_tool_calls": false,
		"text": {"format": {"type":"json_schema","name":"out","schema":{"type":"object"},"strict":true}},
		"reasoning": {"effort":"high","summary":"auto"},
		"max_output_tokens": 300,
		"store": false,
		"include": ["reasoning.encrypted_content"]
	}`
	req, err := ResponsesInbound([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	roles := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		roles[i] = m.Role
	}
	if got := strings.Join(roles, ","); got != "system,user,assistant,tool,tool" {
		t.Fatalf("roles = %s", got)
	}
	m := req.Messages
	wantJSON(t, "instructions", m[0].Content, `"You are a coding agent.\n\nenv: linux"`)
	wantJSON(t, "user", m[1].Content, `[{"type":"text","text":"run ls"},{"type":"image_url","image_url":{"url":"https://x/y.png"}}]`)
	wantJSON(t, "assistant", m[2].Content, `"Running."`)
	wantJSON(t, "calls", m[2].ToolCalls, `[
		{"id":"c1","type":"function","function":{"name":"shell","arguments":"{\"cmd\":\"ls\"}"}},
		{"id":"c2","type":"function","function":{"name":"shell","arguments":"{\"cmd\":\"pwd\"}"}}]`)
	wantJSON(t, "c2 output", m[4].Content, `"/src"`)
	wantJSON(t, "tools", req.Tools, `[{"type":"function","function":{"name":"shell","description":"run","parameters":{"type":"object"},"strict":false}}]`)
	wantJSON(t, "tool_choice", req.ToolChoice, `{"type":"function","function":{"name":"shell"}}`)
	wantJSON(t, "parallel", req.Params["parallel_tool_calls"], `false`)
	wantJSON(t, "response_format", req.Params["response_format"], `{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"},"strict":true}}`)
	wantJSON(t, "effort", req.Params["reasoning_effort"], `"high"`)
	if req.MaxTokens != 300 {
		t.Errorf("MaxTokens = %d", req.MaxTokens)
	}
}

func TestResponsesInbound_FunctionCallWithoutAssistantText(t *testing.T) {
	body := `{"model":"m","input":[
		{"role":"user","content":"hi"},
		{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"}]}`
	req, err := ResponsesInbound([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 || req.Messages[1].Role != "assistant" || req.Messages[1].Content != nil {
		t.Fatalf("messages = %+v", req.Messages)
	}
}

func TestResponsesInbound_RejectsStoredState(t *testing.T) {
	for name, body := range map[string]string{
		"previous_response_id": `{"model":"m","input":"hi","previous_response_id":"resp_1"}`,
		"item_reference":       `{"model":"m","input":[{"type":"item_reference","id":"x"}]}`,
		"web search tool":      `{"model":"m","input":"hi","tools":[{"type":"web_search"}]}`,
		"file input":           `{"model":"m","input":[{"role":"user","content":[{"type":"input_file","file_id":"f"}]}]}`,
	} {
		if _, err := ResponsesInbound([]byte(body)); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
}

// llamaToolDeltas is how llama.cpp streams two parallel tool calls: id and
// name on the first delta for each index, then argument fragments.
var llamaToolDeltas = []string{
	`[{"index":0,"id":"call_a","type":"function","function":{"name":"get_weather","arguments":""}}]`,
	`[{"index":0,"function":{"arguments":"{\"city\":"}}]`,
	`[{"index":0,"function":{"arguments":"\"Paris\"}"}}]`,
	`[{"index":1,"id":"call_b","type":"function","function":{"name":"get_time","arguments":"{}"}}]`,
}

func TestToolCalls_AssemblesStreamedFragments(t *testing.T) {
	var a ToolCalls
	for _, d := range llamaToolDeltas {
		a.Add(json.RawMessage(d))
	}
	wantJSON(t, "calls", a.JSON(), `[
		{"id":"call_a","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
		{"id":"call_b","type":"function","function":{"name":"get_time","arguments":"{}"}}]`)

	// A whole array without indexes, as a non-streaming answer has, is two calls.
	var b ToolCalls
	b.Add(json.RawMessage(`[{"id":"x","function":{"name":"f","arguments":"{}"}},{"function":{"name":"g","arguments":"{}"}}]`))
	calls := b.Calls()
	if len(calls) != 2 || calls[0].ID != "x" || calls[1].ID == "" {
		t.Errorf("calls = %+v; want two, the second given an id", calls)
	}
}

func TestAnthropicStreamer_StreamsToolCallsAsTheyArrive(t *testing.T) {
	s := NewAnthropicStreamer("r", "m")
	var events []string
	events = append(events, s.Delta(types.ChunkMsg{ReasoningDelta: "hmm"})...)
	events = append(events, s.Delta(types.ChunkMsg{Delta: "Checking."})...)
	// The first call's block must open on its first delta, before the rest
	// of its arguments exist.
	first := s.Delta(types.ChunkMsg{ToolCallsDelta: json.RawMessage(llamaToolDeltas[0])})
	if len(first) == 0 || !strings.Contains(strings.Join(first, ""), `"tool_use"`) {
		t.Fatalf("no tool_use block on the first tool delta: %q", first)
	}
	events = append(events, first...)
	for _, d := range llamaToolDeltas[1:] {
		events = append(events, s.Delta(types.ChunkMsg{ToolCallsDelta: json.RawMessage(d)})...)
	}
	events = append(events, s.Done("tool_calls", nil)...)

	type block struct {
		kind, name, args string
		stopped          bool
	}
	var blocks []*block
	open := -1
	var stop string
	for _, e := range events {
		name, p := parseSSE(t, e)
		switch name {
		case "content_block_start":
			if open != -1 {
				t.Fatalf("block %v started while block %d is open", p["index"], open)
			}
			open = int(p["index"].(float64))
			if open != len(blocks) {
				t.Fatalf("block index %d, want %d", open, len(blocks))
			}
			cb := p["content_block"].(map[string]any)
			b := &block{kind: cb["type"].(string)}
			if n, ok := cb["name"].(string); ok {
				b.name = n
			}
			blocks = append(blocks, b)
		case "content_block_delta":
			if d := p["delta"].(map[string]any); d["type"] == "input_json_delta" {
				blocks[open].args += d["partial_json"].(string)
			}
		case "content_block_stop":
			blocks[open].stopped = true
			open = -1
		case "message_delta":
			stop = p["delta"].(map[string]any)["stop_reason"].(string)
		}
	}
	if len(blocks) != 4 {
		t.Fatalf("got %d blocks, want thinking, text, two tool_use", len(blocks))
	}
	want := []block{{"thinking", "", "", true}, {"text", "", "", true},
		{"tool_use", "get_weather", `{"city":"Paris"}`, true}, {"tool_use", "get_time", "{}", true}}
	for i, w := range want {
		if *blocks[i] != w {
			t.Errorf("block %d = %+v, want %+v", i, *blocks[i], w)
		}
	}
	if stop != "tool_use" {
		t.Errorf("stop_reason = %q", stop)
	}
}

func TestResponsesStreamer_EventSequence(t *testing.T) {
	s := NewResponsesStreamer("r1", "m")
	var events []string
	events = append(events, s.Delta(types.ChunkMsg{ReasoningDelta: "think"})...)
	events = append(events, s.Delta(types.ChunkMsg{Delta: "Hel"})...)
	events = append(events, s.Delta(types.ChunkMsg{Delta: "lo"})...)
	for _, d := range llamaToolDeltas {
		events = append(events, s.Delta(types.ChunkMsg{ToolCallsDelta: json.RawMessage(d)})...)
	}
	events = append(events, s.Done("tool_calls", &types.UsageInfo{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7})...)

	var names []string
	var last map[string]any
	for i, e := range events {
		name, p := parseSSE(t, e)
		if p["type"] != name {
			t.Errorf("event %q has type %v", name, p["type"])
		}
		if int(p["sequence_number"].(float64)) != i {
			t.Errorf("event %d (%s) sequence_number = %v", i, name, p["sequence_number"])
		}
		names = append(names, name)
		last = p
	}
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.reasoning_text.delta",
		"response.reasoning_text.done", "response.output_item.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		// The first call's arguments arrive in two pieces and stream as two deltas.
		"response.output_item.added", "response.function_call_arguments.delta", "response.function_call_arguments.delta",
		"response.function_call_arguments.done", "response.output_item.done",
		"response.output_item.added", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(names, "\n"), strings.Join(want, "\n"))
	}
	resp := last["response"].(map[string]any)
	if resp["status"] != "completed" {
		t.Errorf("status = %v", resp["status"])
	}
	out := resp["output"].([]any)
	if len(out) != 4 {
		t.Fatalf("output has %d items, want reasoning, message, two calls", len(out))
	}
	msg := out[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	if msg["text"] != "Hello" {
		t.Errorf("message text = %v", msg["text"])
	}
	fc := out[2].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_a" || fc["arguments"] != `{"city":"Paris"}` {
		t.Errorf("function_call item = %v", fc)
	}
	if u := resp["usage"].(map[string]any); u["output_tokens"].(float64) != 4 {
		t.Errorf("usage = %v", u)
	}
}

func TestResponsesStreamer_IncompleteAndFailed(t *testing.T) {
	s := NewResponsesStreamer("r", "m")
	s.Delta(types.ChunkMsg{Delta: "cut"})
	events := s.Done("length", nil)
	name, p := parseSSE(t, events[len(events)-1])
	if name != "response.incomplete" {
		t.Fatalf("last event = %s, want response.incomplete", name)
	}
	if d := p["response"].(map[string]any)["incomplete_details"].(map[string]any); d["reason"] != "max_output_tokens" {
		t.Errorf("incomplete_details = %v", d)
	}

	s = NewResponsesStreamer("r", "m")
	events = s.Error("server_error", "boom")
	name, p = parseSSE(t, events[len(events)-1])
	if name != "response.failed" || p["response"].(map[string]any)["error"].(map[string]any)["message"] != "boom" {
		t.Errorf("failure event = %s %v", name, p)
	}
}

func TestOpenAIResponsesFullResponse_FunctionCalls(t *testing.T) {
	calls := json.RawMessage(`[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]`)
	resp := OpenAIResponsesFullResponse("r", "m", "", "", "tool_calls", calls, nil)
	out := resp["output"].([]map[string]any)
	if len(out) != 1 || out[0]["type"] != "function_call" || out[0]["call_id"] != "c1" {
		t.Errorf("output = %v", out)
	}
}

func TestFullResponses_CarryReasoning(t *testing.T) {
	msg := OpenAIFullResponse("r", "m", "42", "thought", "stop", nil, nil)["choices"].([]map[string]any)[0]["message"].(map[string]any)
	if msg["reasoning_content"] != "thought" {
		t.Errorf("openai message = %v", msg)
	}
	blocks := AnthropicFullResponse("r", "m", "42", "thought", "stop", nil, nil)["content"].([]map[string]any)
	if len(blocks) != 2 || blocks[0]["type"] != "thinking" || blocks[0]["thinking"] != "thought" || blocks[1]["text"] != "42" {
		t.Errorf("anthropic content = %v", blocks)
	}
	out := OpenAIResponsesFullResponse("r", "m", "42", "thought", "stop", nil, nil)["output"].([]map[string]any)
	if len(out) != 2 || out[0]["type"] != "reasoning" || out[1]["type"] != "message" {
		t.Errorf("responses output = %v", out)
	}
	// No reasoning, no extra field or item.
	if _, ok := OpenAIFullResponse("r", "m", "42", "", "stop", nil, nil)["choices"].([]map[string]any)[0]["message"].(map[string]any)["reasoning_content"]; ok {
		t.Error("empty reasoning_content emitted")
	}
}

func TestAnthropicUsage_InputExcludesCachedTokens(t *testing.T) {
	u := &types.UsageInfo{PromptTokens: 100, CompletionTokens: 5, CacheReadTokens: 70, CacheCreationTokens: 20}
	full := AnthropicFullResponse("r", "m", "x", "", "stop", nil, u)["usage"].(map[string]any)
	if full["input_tokens"] != 10 || full["cache_read_input_tokens"] != 70 || full["cache_creation_input_tokens"] != 20 {
		t.Errorf("full usage = %v", full)
	}
	s := NewAnthropicStreamer("r", "m")
	var delta map[string]any
	for _, e := range s.Done("stop", u) {
		if name, p := parseSSE(t, e); name == "message_delta" {
			delta = p["usage"].(map[string]any)
		}
	}
	// Streaming callers learn the prompt size here: message_start went out
	// before the worker reported it.
	if delta["input_tokens"] != float64(10) || delta["output_tokens"] != float64(5) {
		t.Errorf("message_delta usage = %v", delta)
	}
}

func TestAnthropicInbound_ThinkingSwitch(t *testing.T) {
	for typ, want := range map[string]string{
		"enabled":  `{"enable_thinking":true}`,
		"adaptive": `{"enable_thinking":true}`,
		"disabled": `{"enable_thinking":false}`,
	} {
		req, err := AnthropicInbound([]byte(`{"model":"m","max_tokens":1,"messages":[],"thinking":{"type":"` + typ + `","budget_tokens":1024}}`))
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, typ, req.Params["chat_template_kwargs"], want)
	}
	req, _ := AnthropicInbound([]byte(`{"model":"m","max_tokens":1,"messages":[]}`))
	if _, ok := req.Params["chat_template_kwargs"]; ok {
		t.Error("chat_template_kwargs set without a thinking setting")
	}
}

func TestToolStream_LateNameAndFinish(t *testing.T) {
	ts := newToolStream()
	// No name yet: nothing can open.
	if steps := ts.add(json.RawMessage(`[{"index":0,"function":{"arguments":"{\"a\""}}]`)); len(steps) != 0 {
		t.Fatalf("steps before the name arrived: %+v", steps)
	}
	steps := ts.add(json.RawMessage(`[{"index":0,"id":"c","function":{"name":"f","arguments":":1}"}}]`))
	if len(steps) != 2 || steps[0].kind != 'o' || steps[1].kind != 'a' || steps[1].args != `{"a":1}` {
		t.Fatalf("steps = %+v; want open, then the arguments buffered so far", steps)
	}
	// A call whose name never comes is still sent at the end.
	ts.add(json.RawMessage(`[{"index":1,"function":{"arguments":"{}"}}]`))
	var kinds []byte
	for _, st := range ts.finish() {
		kinds = append(kinds, st.kind)
	}
	if string(kinds) != "coac" {
		t.Errorf("finish steps = %q, want close, open, args, close", kinds)
	}
}
