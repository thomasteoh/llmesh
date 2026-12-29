package translate

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
)

type rvAns struct {
	Text, Reasoning, Stop string
	Calls                 []toolCall
	Usage                 string
}

func rvEvents(t testing.TB, lines []string) (names []string, data []map[string]any) {
	for _, l := range lines {
		n, d, ok := strings.Cut(l, "\n")
		if !ok || !strings.HasPrefix(n, "event: ") || !strings.HasPrefix(d, "data: ") {
			t.Fatalf("malformed event %q", l)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(d[6:]), &m); err != nil {
			t.Fatal(err)
		}
		if m["type"] != n[7:] {
			t.Fatalf("type mismatch %q", l)
		}
		names, data = append(names, n[7:]), append(data, m)
	}
	return
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

func rvAnthropicStream(t testing.TB, chunks []types.ChunkMsg) (a rvAns) {
	s := NewAnthropicStreamer("r", "m")
	var ev []string
	for _, c := range chunks {
		ev = append(ev, s.Delta(c)...)
		if c.Done {
			ev = append(ev, s.Done(c.FinishReason, c.Usage)...)
		}
	}
	names, data := rvEvents(t, ev)
	open, next, kind := false, 0, ""
	for i, n := range names {
		d := data[i]
		if (i == 0) != (n == "message_start") || (i == len(names)-1) != (n == "message_stop") {
			t.Fatalf("bad order %v", names)
		}
		switch n {
		case "content_block_start":
			if open || int(d["index"].(float64)) != next {
				t.Fatalf("overlap/index %v", names)
			}
			open = true
			b := d["content_block"].(map[string]any)
			kind = b["type"].(string)
			if kind == "tool_use" {
				a.Calls = append(a.Calls, toolCall{ID: b["id"].(string), Name: b["name"].(string)})
			}
		case "content_block_delta":
			if !open || int(d["index"].(float64)) != next {
				t.Fatal("delta outside block")
			}
			b := d["delta"].(map[string]any)
			switch b["type"] {
			case "text_delta":
				a.Text += b["text"].(string)
			case "thinking_delta":
				a.Reasoning += b["thinking"].(string)
			case "input_json_delta":
				a.Calls[len(a.Calls)-1].Args += b["partial_json"].(string)
			}
		case "content_block_stop":
			if !open {
				t.Fatal("stop w/o start")
			}
			open = false
			next++
		case "message_delta":
			if open {
				t.Fatal("message_delta with open block")
			}
			a.Stop = d["delta"].(map[string]any)["stop_reason"].(string)
			a.Usage = js(d["usage"])
		}
	}
	return
}

func rvJSON(v any) map[string]any { var m map[string]any; json.Unmarshal(mustMarshal(v), &m); return m }

func rvCollect(chunks []types.ChunkMsg) (text, reasoning, finish string, tc json.RawMessage, u *types.UsageInfo) {
	var calls ToolCalls
	finish = "stop"
	for _, c := range chunks { // as batchResponse does
		text += c.Delta
		reasoning += c.ReasoningDelta
		calls.Add(c.ToolCallsDelta)
		if c.Done {
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
			u = c.Usage
		}
	}
	return text, reasoning, finish, calls.JSON(), u
}

func rvAnthropicBatch(chunks []types.ChunkMsg) (a rvAns) {
	text, r, f, tc, u := rvCollect(chunks)
	m := rvJSON(AnthropicFullResponse("r", "m", text, r, f, tc, u))
	for _, x := range m["content"].([]any) {
		b := x.(map[string]any)
		switch b["type"] {
		case "text":
			a.Text += b["text"].(string)
		case "thinking":
			a.Reasoning += b["thinking"].(string)
		case "tool_use":
			a.Calls = append(a.Calls, toolCall{b["id"].(string), b["name"].(string), js(b["input"])})
		}
	}
	a.Stop, a.Usage = m["stop_reason"].(string), js(m["usage"])
	return
}

func rvRespObj(m map[string]any) (a rvAns) {
	for _, x := range m["output"].([]any) {
		b := x.(map[string]any)
		switch b["type"] {
		case "message":
			a.Text += b["content"].([]any)[0].(map[string]any)["text"].(string)
		case "reasoning":
			a.Reasoning += b["content"].([]any)[0].(map[string]any)["text"].(string)
		case "function_call":
			a.Calls = append(a.Calls, toolCall{b["call_id"].(string), b["name"].(string), b["arguments"].(string)})
			a.Stop += b["status"].(string) + ","
		}
	}
	a.Stop += m["status"].(string) + js(m["incomplete_details"])
	a.Usage = js(m["usage"])
	return
}

func rvResponsesStream(t testing.TB, chunks []types.ChunkMsg) (final, deltas rvAns) {
	s := NewResponsesStreamer("r", "m")
	var ev []string
	for _, c := range chunks {
		ev = append(ev, s.Delta(c)...)
		if c.Done {
			ev = append(ev, s.Done(c.FinishReason, c.Usage)...)
		}
	}
	names, data := rvEvents(t, ev)
	ids := map[string]bool{}
	open := ""
	added := 0
	for i, n := range names {
		d := data[i]
		if int(d["sequence_number"].(float64)) != i {
			t.Fatal("sequence")
		}
		switch n {
		case "response.output_item.added":
			it := d["item"].(map[string]any)
			id := it["id"].(string)
			if ids[id] || open != "" || int(d["output_index"].(float64)) != added {
				t.Fatalf("item %s dup/overlap/index", id)
			}
			ids[id], open = true, id
			added++
			if it["type"] == "function_call" {
				deltas.Calls = append(deltas.Calls, toolCall{it["call_id"].(string), it["name"].(string), ""})
			}
		case "response.output_item.done":
			if d["item"].(map[string]any)["id"] != open {
				t.Fatal("done for other item")
			}
			open = ""
		case "response.output_text.delta":
			deltas.Text += d["delta"].(string)
		case "response.reasoning_text.delta":
			deltas.Reasoning += d["delta"].(string)
		case "response.function_call_arguments.delta":
			if d["item_id"] != open {
				t.Fatal("args for other item")
			}
			deltas.Calls[len(deltas.Calls)-1].Args += d["delta"].(string)
		case "response.completed", "response.incomplete":
			if i != len(names)-1 || open != "" {
				t.Fatal("terminal misplaced")
			}
			final = rvRespObj(d["response"].(map[string]any))
		}
	}
	return
}

func rvOpenAIStream(chunks []types.ChunkMsg) (a rvAns) { // as streamResponse does
	s := NewOpenAIStreamer("r", "m")
	var calls ToolCalls
	eat := func(l string) {
		var m openAIChunk
		if json.Unmarshal([]byte(l[6:]), &m) != nil {
			panic(l)
		}
		d := m.Choices[0].Delta
		a.Text += d.Content
		a.Reasoning += d.ReasoningContent
		calls.Add(d.ToolCalls)
		if m.Choices[0].FinishReason != nil {
			a.Stop += *m.Choices[0].FinishReason
		}
		if m.Usage != nil {
			a.Usage = js(m.Usage)
		}
	}
	for _, c := range chunks {
		if c.Delta != "" || c.ReasoningDelta != "" || len(c.ToolCallsDelta) > 0 {
			x := c
			x.Done, x.FinishReason, x.Usage = false, "", nil
			eat(s.Chunk(x))
		}
		if c.Done {
			c.Delta, c.ReasoningDelta, c.ToolCallsDelta = "", "", nil
			eat(s.Chunk(c))
		}
	}
	a.Calls = calls.Calls()
	return
}

func rvOpenAIBatch(chunks []types.ChunkMsg) (a rvAns) {
	text, r, f, tc, u := rvCollect(chunks)
	m := rvJSON(OpenAIFullResponse("r", "m", text, r, f, tc, u))
	c := m["choices"].([]any)[0].(map[string]any)
	msg := c["message"].(map[string]any)
	a.Text = msg["content"].(string)
	a.Reasoning, _ = msg["reasoning_content"].(string)
	a.Calls = parseOpenAIToolCalls(mustMarshal(msg["tool_calls"]))
	a.Stop = c["finish_reason"].(string)
	if m["usage"] != nil {
		a.Usage = js(m["usage"])
	}
	return
}

func normArgs(a rvAns) rvAns {
	out := a
	out.Calls = nil
	for _, c := range a.Calls {
		var v any
		if json.Unmarshal([]byte(c.Args), &v) == nil {
			c.Args = js(v)
		}
		out.Calls = append(out.Calls, c)
	}
	return out
}

var rvWords = []string{"a", " ", "\n", "héé", "日本", "<b>&", "\u2028", "\"q\"", "\\", "😀", "\x00", "data: x\n\n"}

func rvText(r *rand.Rand) string {
	s := ""
	for i := 0; i <= r.Intn(3); i++ {
		s += rvWords[r.Intn(len(rvWords))]
	}
	return s
}

// rvChunks makes a well-formed answer: reasoning, text, then calls in order.
func rvChunks(r *rand.Rand) []types.ChunkMsg {
	var out []types.ChunkMsg
	ka := func() {
		if r.Intn(5) == 0 {
			out = append(out, types.ChunkMsg{})
		}
	}
	for i := r.Intn(4); i > 0; i-- {
		out = append(out, types.ChunkMsg{ReasoningDelta: rvText(r)})
		ka()
	}
	for i := r.Intn(4); i > 0; i-- {
		out = append(out, types.ChunkMsg{Delta: rvText(r)})
		ka()
	}
	n := r.Intn(4)
	for i := 0; i < n; i++ {
		args := js(map[string]any{rvText(r): rvText(r), "n": r.Intn(9)})
		first := map[string]any{"index": i, "id": fmt.Sprint("id", i), "type": "function", "function": map[string]any{"name": "f", "arguments": ""}}
		if r.Intn(2) == 0 {
			first["function"].(map[string]any)["arguments"] = args
			args = ""
		}
		out = append(out, types.ChunkMsg{ToolCallsDelta: mustMarshal([]any{first})})
		for args != "" {
			k := 1 + r.Intn(len(args))
			for k < len(args) && args[k]&0xC0 == 0x80 {
				k++
			}
			out = append(out, types.ChunkMsg{ToolCallsDelta: mustMarshal([]any{map[string]any{"index": i, "function": map[string]any{"arguments": args[:k]}}})})
			args = args[k:]
			ka()
		}
	}
	d := types.ChunkMsg{Done: true, FinishReason: []string{"stop", "tool_calls", "length", "content_filter"}[r.Intn(4)]}
	if r.Intn(2) == 0 {
		d.Usage = &types.UsageInfo{PromptTokens: 100 + r.Intn(50), CompletionTokens: r.Intn(9), CacheReadTokens: r.Intn(60), CacheCreationTokens: r.Intn(40)}
		d.Usage.TotalTokens = d.Usage.PromptTokens + d.Usage.CompletionTokens
	}
	if len(out) > 0 && r.Intn(3) == 0 { // content on the Done chunk
		l := out[len(out)-1]
		l.Done, l.FinishReason, l.Usage = true, d.FinishReason, d.Usage
		out[len(out)-1] = l
	} else {
		out = append(out, d)
	}
	return out
}

func rvCompare(t testing.TB, chunks []types.ChunkMsg) (diffs []string) {
	add := func(n string, s, b rvAns) {
		if js(normArgs(s)) != js(normArgs(b)) {
			diffs = append(diffs, fmt.Sprintf("%s\n  stream %+v\n  batch  %+v", n, s, b))
		}
	}
	add("openai", rvOpenAIStream(chunks), rvOpenAIBatch(chunks))
	add("anthropic", rvAnthropicStream(t, chunks), rvAnthropicBatch(chunks))
	text, r, f, tc, u := rvCollect(chunks)
	fin, del := rvResponsesStream(t, chunks)
	add("responses", fin, rvRespObj(rvJSON(OpenAIResponsesFullResponse("r", "m", text, r, f, tc, u))))
	del.Stop, del.Usage = fin.Stop, fin.Usage
	add("responses deltas/final", del, fin)
	return
}

func TestStreamEqualsBatch(t *testing.T) {
	const n = 3000
	for i := 0; i < n; i++ {
		c := rvChunks(rand.New(rand.NewSource(int64(i))))
		if d := rvCompare(t, c); d != nil {
			t.Fatalf("seed %d: %s\n%s", i, strings.Join(d, "\n"), js(c))
		}
	}
}

func rvCallsBody(n int) []byte {
	return []byte(`{"model":"m","input":[` + strings.TrimSuffix(strings.Repeat(`{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},`, n), ",") + `]}`)
}

func FuzzInbound(f *testing.F) {
	for _, s := range []string{
		`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"x"}}]},{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"r"}],"stop":["a"],"tools":[{"type":"function","function":{"name":"f","parameters":{}}}],"temperature":0}`,
		`{"model":"m","system":[{"type":"text","text":"s"}],"max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"t"},{"type":"tool_use","id":"a","name":"f","input":{"a":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":[{"type":"text","text":"r"},{"type":"image","source":{"type":"base64","media_type":"i","data":"d"}}]}]}],"tools":[{"name":"f","input_schema":{}}],"tool_choice":{"type":"tool","name":"f"},"thinking":{"type":"enabled"}}`,
		`{"model":"m","instructions":"i","input":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"x"}]},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"o"}]},{"role":"user","content":[{"type":"input_image","image_url":"u"}]}],"text":{"format":{"type":"json_schema","name":"n","schema":{}}},"tools":[{"type":"function","name":"f"}],"tool_choice":"auto"}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		for i, in := range []func([]byte) (*types.InferenceRequest, error){OpenAIInbound, AnthropicInbound, ResponsesInbound,
			func(b []byte) (*types.InferenceRequest, error) { return AnthropicInboundNative(b, nil) }} {
			req, err := in(b)
			if err != nil {
				continue
			}
			if _, err := json.Marshal(types.JobMsg{Request: *req}); err != nil {
				t.Fatalf("translator %d: accepted but cannot be sent: %v", i, err)
			}
		}
	})
}

func FuzzToolDeltas(f *testing.F) {
	f.Add([]byte(`[{"index":0,"id":"a","function":{"name":"f","arguments":"{"}}]`), []byte(`[{"index":0,"function":{"arguments":"}"}},{"index":1}]`), "x")
	f.Fuzz(func(t *testing.T, a, b []byte, s string) {
		for _, x := range [][]byte{a, b} {
			if len(x) > 0 && !json.Valid(x) {
				return
			}
		}
		c := []types.ChunkMsg{{ToolCallsDelta: a}, {Delta: s}, {ToolCallsDelta: b, ReasoningDelta: s}, {Done: true, FinishReason: "stop"}}
		rvAnthropicStream(t, c) // structure checks
		rvResponsesStream(t, c)
		rvAnthropicBatch(c)
		rvOpenAIBatch(c)
	})
}

func TestEmptyTextPart(t *testing.T) {
	r, _ := ResponsesInbound([]byte(`{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":""},{"type":"input_image","image_url":"data:x"}]}]}`))
	a, _ := AnthropicInbound([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":""},{"type":"image","source":{"type":"url","url":"u"}}]}]}`))
	for _, q := range []*types.InferenceRequest{r, a} {
		if strings.Contains(string(q.Messages[0].Content), `{"type":"text"}`) {
			t.Errorf("text part without text: %s", q.Messages[0].Content)
		}
	}
	r, err := ResponsesInbound([]byte(`{"model":"m","input":null}`))
	if err == nil {
		t.Errorf("input null accepted: %s", js(r.Messages))
	}
	r, _ = ResponsesInbound([]byte(`{"model":"m","input":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"ONE"}]},{"type":"reasoning","content":[{"type":"reasoning_text","text":"TWO"}]},{"role":"assistant","content":"x"}]}`))
	if !strings.Contains(js(r.Messages), "ONE") {
		t.Errorf("first of two reasoning items lost: %s", js(r.Messages))
	}
}

// A turn's calls are gathered in one pass, however many there are.
func TestResponsesInbound_ManyCalls(t *testing.T) {
	const n = 20000
	at := time.Now()
	req, err := ResponsesInbound(rvCallsBody(n))
	if err != nil {
		t.Fatal(err)
	}
	var calls []json.RawMessage
	if err := json.Unmarshal(req.Messages[0].ToolCalls, &calls); err != nil || len(calls) != n {
		t.Errorf("%d calls, %v", len(calls), err)
	}
	if d := time.Since(at); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
}
