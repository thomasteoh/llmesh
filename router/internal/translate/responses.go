package translate

import (
	"encoding/json"
	"fmt"
	"strings"

	"llmesh/pkg/types"
)

// The OpenAI Responses API is converted into the internal chat shape on the
// way in, and the worker's chat-shaped output back into Responses items and
// events on the way out. The router keeps no conversation state, so a caller
// must send the whole conversation each turn (store=false style); requests
// that refer to stored state are rejected rather than answered without it.

type responsesRequest struct {
	Model             string          `json:"model"`
	Input             json.RawMessage `json:"input"`
	Instructions      string          `json:"instructions"`
	MaxOutputTokens   int             `json:"max_output_tokens"`
	Temperature       *float64        `json:"temperature"`
	TopP              *float64        `json:"top_p"`
	Stream            bool            `json:"stream"`
	Tools             []responsesTool `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls json.RawMessage `json:"parallel_tool_calls"`
	PreviousResponse  string          `json:"previous_response_id"`
	Conversation      json.RawMessage `json:"conversation"`
	Text              *struct {
		Format *struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Schema      json.RawMessage `json:"schema"`
			Strict      *bool           `json:"strict,omitempty"`
		} `json:"format"`
	} `json:"text"`
	Reasoning *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
}

type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict,omitempty"`
}

type responsesItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// function_call / function_call_output
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// reasoningText is a reasoning item's raw text, which is how this router sends
// it. Summaries and encrypted reasoning are for OpenAI's own models.
func (it responsesItem) reasoningText() string {
	var parts []responsesPart
	if json.Unmarshal(it.Content, &parts) != nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == "reasoning_text" {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

type responsesPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Refusal  string `json:"refusal"`
	ImageURL string `json:"image_url"`
	FileID   string `json:"file_id"`
	Detail   string `json:"detail"`
}

// ResponsesInbound converts an OpenAI Responses API body to an InferenceRequest.
func ResponsesInbound(body []byte) (*types.InferenceRequest, error) {
	var r responsesRequest
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("responses parse: %w", err)
	}
	if err := checkFieldNames(body); err != nil {
		return nil, fmt.Errorf("responses parse: %w", err)
	}
	if r.PreviousResponse != "" || !isNull(r.Conversation) {
		return nil, fmt.Errorf("previous_response_id and conversation are not supported: this server stores no responses, so send the full input each turn")
	}
	req := &types.InferenceRequest{
		Model:       r.Model,
		MaxTokens:   r.MaxOutputTokens,
		Temperature: r.Temperature,
		TopP:        r.TopP,
		Stream:      r.Stream,
		SourceFmt:   "openai-responses",
	}
	if r.Instructions != "" {
		req.Messages = append(req.Messages, types.Message{Role: "system", Content: mustMarshal(r.Instructions)})
	}

	if isNull(r.Input) {
		return nil, fmt.Errorf("input is required")
	}
	var s string
	if json.Unmarshal(r.Input, &s) == nil {
		req.Messages = append(req.Messages, types.Message{Role: "user", Content: r.Input})
	} else {
		var items []responsesItem
		if err := json.Unmarshal(r.Input, &items); err != nil {
			return nil, fmt.Errorf("input must be a string or an array of items")
		}
		// Calls and reasoning are gathered and written once, when the turn
		// they belong to ends: a turn may have thousands.
		var calls []any
		var thoughts []string // of the turn so far
		waiting := 0          // how many of them nothing has followed yet
		endTurn := func() {
			if last := len(req.Messages) - 1; last >= 0 && req.Messages[last].Role == "assistant" {
				if len(calls) > 0 {
					req.Messages[last].ToolCalls = mustMarshal(calls)
				}
				req.Messages[last].ReasoningContent = strings.Join(thoughts[:len(thoughts)-waiting], "\n")
			}
			calls, thoughts = nil, thoughts[len(thoughts)-waiting:]
		}
		for i, it := range items {
			if it.Type == "reasoning" {
				// It precedes the message or call it led to.
				if s := it.reasoningText(); s != "" {
					thoughts = append(thoughts, s)
					waiting++
				}
				continue
			}
			if it.Type == "function_call" {
				if n := len(req.Messages); n == 0 || req.Messages[n-1].Role != "assistant" {
					endTurn()
					req.Messages = append(req.Messages, types.Message{Role: "assistant"})
				}
				calls = append(calls, map[string]any{
					"id":       it.CallID,
					"type":     "function",
					"function": map[string]any{"name": it.Name, "arguments": it.Arguments},
				})
				waiting = 0
				continue
			}
			endTurn()
			if err := appendResponsesItem(req, it); err != nil {
				return nil, fmt.Errorf("input[%d]: %w", i, err)
			}
			if req.Messages[len(req.Messages)-1].Role != "assistant" {
				thoughts = nil // they led to nothing of the assistant's
			}
			waiting = 0
		}
		endTurn()
	}
	mergeLeadingSystem(req)

	if len(r.Tools) > 0 {
		tools := make([]map[string]any, 0, len(r.Tools))
		for _, t := range r.Tools {
			if t.Type != "function" {
				return nil, fmt.Errorf("tool type %q is not supported", t.Type)
			}
			params := t.Parameters
			if isNull(params) {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			fn := map[string]any{"name": t.Name, "parameters": params}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if t.Strict != nil {
				fn["strict"] = *t.Strict
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		req.Tools = mustMarshal(tools)
	}
	if !isNull(r.ToolChoice) {
		choice, err := responsesToolChoice(r.ToolChoice)
		if err != nil {
			return nil, err
		}
		req.ToolChoice = choice
	}
	if !isNull(r.ParallelToolCalls) {
		setParam(&req.Params, "parallel_tool_calls", r.ParallelToolCalls)
	}
	if r.Text != nil && r.Text.Format != nil {
		switch f := r.Text.Format; f.Type {
		case "", "text":
		case "json_object":
			setParam(&req.Params, "response_format", mustMarshal(map[string]any{"type": "json_object"}))
		case "json_schema":
			js := map[string]any{"name": f.Name, "schema": f.Schema}
			if f.Description != "" {
				js["description"] = f.Description
			}
			if f.Strict != nil {
				js["strict"] = *f.Strict
			}
			setParam(&req.Params, "response_format", mustMarshal(map[string]any{"type": "json_schema", "json_schema": js}))
		default:
			return nil, fmt.Errorf("text.format type %q is not supported", f.Type)
		}
	}
	if r.Reasoning != nil && r.Reasoning.Effort != "" {
		setParam(&req.Params, "reasoning_effort", mustMarshal(r.Reasoning.Effort))
	}
	return req, nil
}

// mergeLeadingSystem joins the system messages a request opens with into one.
// Responses callers send instructions and a developer message, and many chat
// templates refuse a system message anywhere but first.
func mergeLeadingSystem(req *types.InferenceRequest) {
	var texts []string
	for _, m := range req.Messages {
		var s string
		if m.Role != "system" || json.Unmarshal(m.Content, &s) != nil {
			break
		}
		texts = append(texts, s)
	}
	if len(texts) < 2 {
		return
	}
	merged := types.Message{Role: "system", Content: mustMarshal(strings.Join(texts, "\n\n"))}
	req.Messages = append([]types.Message{merged}, req.Messages[len(texts):]...)
}

// appendResponsesItem adds one input item to req.Messages, other than a
// function_call: those join the assistant message before them, which is how chat
// completions represents a turn that called several tools.
func appendResponsesItem(req *types.InferenceRequest, it responsesItem) error {
	switch it.Type {
	case "", "message":
		role := it.Role
		switch role {
		case "developer":
			role = "system"
		case "user", "assistant", "system":
		default:
			return fmt.Errorf("role %q is not supported", it.Role)
		}
		content, err := responsesContent(it.Content)
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, types.Message{Role: role, Content: content})
	case "function_call_output":
		text, err := responsesOutputText(it.Output)
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, types.Message{Role: "tool", ToolCallID: it.CallID, Content: mustMarshal(text)})
	default:
		return fmt.Errorf("item type %q is not supported", it.Type)
	}
	return nil
}

// responsesContent converts a message's content, a string or an array of
// input_text / output_text / input_image parts, into chat content.
func responsesContent(raw json.RawMessage) (json.RawMessage, error) {
	if isNull(raw) {
		return mustMarshal(""), nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return raw, nil
	}
	var in []responsesPart
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of parts")
	}
	parts := make([]contentPart, 0, len(in))
	for _, p := range in {
		switch p.Type {
		case "input_text", "output_text", "text":
			parts = append(parts, contentPart{Type: "text", Text: p.Text})
		case "refusal":
			parts = append(parts, contentPart{Type: "text", Text: p.Refusal})
		case "input_image":
			if p.ImageURL == "" {
				return nil, fmt.Errorf("input_image needs image_url; file_id is not supported")
			}
			parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: p.ImageURL, Detail: p.Detail}})
		default:
			return nil, fmt.Errorf("content part type %q is not supported", p.Type)
		}
	}
	return partsContent(parts), nil
}

// responsesOutputText flattens a function_call_output's output, which is a
// string or an array of input_text parts.
func responsesOutputText(raw json.RawMessage) (string, error) {
	if isNull(raw) {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var in []responsesPart
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("function_call_output output must be a string or an array of parts")
	}
	texts := make([]string, 0, len(in))
	for _, p := range in {
		if p.Type != "input_text" && p.Type != "output_text" && p.Type != "text" {
			return "", fmt.Errorf("function_call_output part type %q is not supported", p.Type)
		}
		texts = append(texts, p.Text)
	}
	return strings.Join(texts, "\n"), nil
}

func responsesToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "auto", "none", "required":
			return raw, nil
		}
		return nil, fmt.Errorf("tool_choice %q is not supported", s)
	}
	var tc struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil || tc.Type != "function" {
		return nil, fmt.Errorf("tool_choice must be auto, none, required, or a function")
	}
	return mustMarshal(map[string]any{"type": "function", "function": map[string]any{"name": tc.Name}}), nil
}

// --- Outbound ---

// responsesStatus maps a chat finish_reason onto a response's status and,
// when it stopped early, the reason the Responses API gives.
func responsesStatus(finishReason string) (status string, incomplete map[string]any) {
	if finishReason == "length" {
		return "incomplete", map[string]any{"reason": "max_output_tokens"}
	}
	return "completed", nil
}

func responsesUsage(u *types.UsageInfo) map[string]any {
	m := map[string]any{
		"input_tokens":          u.PromptTokens,
		"output_tokens":         u.CompletionTokens,
		"total_tokens":          u.TotalTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": u.CacheReadTokens},
		"output_tokens_details": map[string]any{"reasoning_tokens": 0},
	}
	return m
}

// responseObject is the response resource carried by non-streaming replies
// and by the created/completed stream events.
func responseObject(id, model string, created int64, status string, output []map[string]any) map[string]any {
	if output == nil {
		output = []map[string]any{}
	}
	return map[string]any{
		"id":                  id,
		"object":              "response",
		"created_at":          created,
		"model":               model,
		"status":              status,
		"output":              output,
		"error":               nil,
		"incomplete_details":  nil,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
	}
}

func messageItem(id, text string) map[string]any {
	return map[string]any{
		"id":     id,
		"type":   "message",
		"status": "completed",
		"role":   "assistant",
		"content": []map[string]any{
			{"type": "output_text", "text": text, "annotations": []any{}},
		},
	}
}

func functionCallItem(id string, tc toolCall, status string) map[string]any {
	return map[string]any{
		"id":        id,
		"type":      "function_call",
		"status":    status,
		"call_id":   tc.ID,
		"name":      tc.Name,
		"arguments": tc.Args,
	}
}

func reasoningItem(id, text string) map[string]any {
	return map[string]any{
		"id":      id,
		"type":    "reasoning",
		"summary": []any{},
		"content": []map[string]any{{"type": "reasoning_text", "text": text}},
	}
}

// OpenAIResponsesFullResponse assembles a complete non-streaming Responses API
// response: a reasoning item when there was reasoning, a message item for the
// text, and a function_call item per tool call.
func OpenAIResponsesFullResponse(requestID, model, content, reasoning, finishReason string, toolCalls json.RawMessage, usage *types.UsageInfo) map[string]any {
	var output []map[string]any
	if reasoning != "" {
		output = append(output, reasoningItem("rs_"+requestID, reasoning))
	}
	calls := parseOpenAIToolCalls(toolCalls)
	if content != "" || len(calls) == 0 {
		output = append(output, messageItem("msg_"+requestID, content))
	}
	for i, tc := range calls {
		status := "completed"
		if finishReason == "length" && i == len(calls)-1 {
			status = "incomplete" // cut off; not to be run
		}
		output = append(output, functionCallItem(fmt.Sprintf("fc_%s_%d", requestID, i), tc, status))
	}
	status, incomplete := responsesStatus(finishReason)
	resp := responseObject(requestID, model, nowUnix(), status, output)
	if incomplete != nil {
		resp["incomplete_details"] = incomplete
	}
	if usage != nil {
		resp["usage"] = responsesUsage(usage)
	}
	return resp
}

// ResponsesStreamer emits a Responses API event stream: response.created,
// then for each output item output_item.added, its deltas and
// output_item.done, then response.completed (or response.incomplete) carrying
// the whole response. Every event has a sequence_number. Reasoning becomes a
// reasoning item streamed as reasoning_text deltas; each tool call becomes a
// function_call item as soon as its name arrives, its arguments streamed as
// function_call_arguments deltas. Items never overlap: opening one closes
// the one before.
// Used by one request goroutine; needs no synchronisation.
type ResponsesStreamer struct {
	id, model string
	created   int64
	seq       int
	started   bool

	reasoningOpen bool
	reasoning     strings.Builder
	textOpen      bool
	text          strings.Builder
	output        []map[string]any
	tools         toolStream
	toolIndex     int // output_index of the open function_call item
	messages      int // message items finished
	reasonings    int // reasoning items finished
	truncated     bool
}

// NewResponsesStreamer returns a streamer for the given request and model.
func NewResponsesStreamer(requestID, model string) *ResponsesStreamer {
	return &ResponsesStreamer{id: requestID, model: model, created: nowUnix(), tools: newToolStream()}
}

func (s *ResponsesStreamer) event(name string, payload map[string]any) string {
	payload["type"] = name
	payload["sequence_number"] = s.seq
	s.seq++
	return sseEvent(name, payload)
}

func (s *ResponsesStreamer) start() []string {
	if s.started {
		return nil
	}
	s.started = true
	return []string{
		s.event("response.created", map[string]any{"response": responseObject(s.id, s.model, s.created, "in_progress", nil)}),
		s.event("response.in_progress", map[string]any{"response": responseObject(s.id, s.model, s.created, "in_progress", nil)}),
	}
}

// Text or reasoning that resumes after a tool call is an item of its own, and
// ids must be unique, so all but the first are numbered.
func (s *ResponsesStreamer) reasoningID() string { return numberedID("rs_"+s.id, s.reasonings) }
func (s *ResponsesStreamer) messageID() string   { return numberedID("msg_"+s.id, s.messages) }

func numberedID(id string, n int) string {
	if n == 0 {
		return id
	}
	return fmt.Sprintf("%s_%d", id, n)
}

// responsesDelta is the event sent once per token, hence a struct.
type responsesDelta struct {
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	Logprobs       *[]any `json:"logprobs,omitempty"`
}

func (s *ResponsesStreamer) deltaEvent(name, itemID, delta string, logprobs *[]any) string {
	ev := responsesDelta{Type: name, SequenceNumber: s.seq, ItemID: itemID,
		OutputIndex: len(s.output), Delta: delta, Logprobs: logprobs}
	s.seq++
	return sseEvent(name, ev)
}

var noLogprobs = &[]any{}

// Delta returns the events for one chunk of streamed output.
func (s *ResponsesStreamer) Delta(chunk types.ChunkMsg) []string {
	out := s.start()
	if chunk.ReasoningDelta != "" && !s.textOpen {
		if !s.reasoningOpen {
			out = append(out, s.toolEvents(s.tools.closeOpen())...)
			s.reasoningOpen = true
			out = append(out, s.event("response.output_item.added", map[string]any{
				"output_index": len(s.output),
				"item":         map[string]any{"id": s.reasoningID(), "type": "reasoning", "summary": []any{}},
			}))
		}
		s.reasoning.WriteString(chunk.ReasoningDelta)
		out = append(out, s.deltaEvent("response.reasoning_text.delta", s.reasoningID(), chunk.ReasoningDelta, nil))
	}
	if chunk.Delta == "" {
		return append(out, s.toolEvents(s.tools.add(chunk.ToolCallsDelta))...)
	}
	out = append(out, s.closeReasoning()...)
	if !s.textOpen {
		out = append(out, s.toolEvents(s.tools.closeOpen())...)
		s.textOpen = true
		out = append(out,
			s.event("response.output_item.added", map[string]any{
				"output_index": len(s.output),
				"item": map[string]any{
					"id": s.messageID(), "type": "message", "status": "in_progress",
					"role": "assistant", "content": []any{},
				},
			}),
			s.event("response.content_part.added", map[string]any{
				"item_id":       s.messageID(),
				"output_index":  len(s.output),
				"content_index": 0,
				"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
			}))
	}
	s.text.WriteString(chunk.Delta)
	out = append(out, s.deltaEvent("response.output_text.delta", s.messageID(), chunk.Delta, noLogprobs))
	return append(out, s.toolEvents(s.tools.add(chunk.ToolCallsDelta))...)
}

func (s *ResponsesStreamer) functionCallID(pos int) string {
	return fmt.Sprintf("fc_%s_%d", s.id, pos)
}

func (s *ResponsesStreamer) toolEvents(steps []toolStep) []string {
	var out []string
	for _, st := range steps {
		itemID := s.functionCallID(st.pos)
		switch st.kind {
		case 'o':
			out = append(out, s.closeReasoning()...)
			out = append(out, s.closeText()...)
			s.toolIndex = len(s.output)
			out = append(out, s.event("response.output_item.added", map[string]any{
				"output_index": s.toolIndex,
				"item":         functionCallItem(itemID, toolCall{ID: st.call.ID, Name: st.call.Name}, "in_progress"),
			}))
		case 'a':
			out = append(out, s.event("response.function_call_arguments.delta", map[string]any{
				"item_id": itemID, "output_index": s.toolIndex, "delta": st.args,
			}))
		case 'c':
			status := "completed"
			if s.truncated {
				status = "incomplete" // cut off; not to be run
			}
			item := functionCallItem(itemID, st.call, status)
			out = append(out,
				s.event("response.function_call_arguments.done", map[string]any{
					"item_id": itemID, "output_index": s.toolIndex, "arguments": st.call.Args,
				}),
				s.event("response.output_item.done", map[string]any{"output_index": s.toolIndex, "item": item}))
			s.output = append(s.output, item)
		}
	}
	return out
}

func (s *ResponsesStreamer) closeReasoning() []string {
	if !s.reasoningOpen {
		return nil
	}
	s.reasoningOpen = false
	text := s.reasoning.String()
	item := reasoningItem(s.reasoningID(), text)
	out := []string{
		s.event("response.reasoning_text.done", map[string]any{
			"item_id": s.reasoningID(), "output_index": len(s.output), "content_index": 0, "text": text,
		}),
		s.event("response.output_item.done", map[string]any{"output_index": len(s.output), "item": item}),
	}
	s.output = append(s.output, item)
	s.reasoning.Reset()
	s.reasonings++
	return out
}

func (s *ResponsesStreamer) closeText() []string {
	if !s.textOpen {
		return nil
	}
	s.textOpen = false
	text := s.text.String()
	item := messageItem(s.messageID(), text)
	idx := len(s.output)
	out := []string{
		s.event("response.output_text.done", map[string]any{
			"item_id": s.messageID(), "output_index": idx, "content_index": 0, "text": text, "logprobs": []any{},
		}),
		s.event("response.content_part.done", map[string]any{
			"item_id": s.messageID(), "output_index": idx, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
		}),
		s.event("response.output_item.done", map[string]any{"output_index": idx, "item": item}),
	}
	s.output = append(s.output, item)
	s.text.Reset()
	s.messages++
	return out
}

// Done returns the closing events. usage may be nil.
func (s *ResponsesStreamer) Done(finishReason string, usage *types.UsageInfo) []string {
	out := s.start()
	out = append(out, s.closeReasoning()...)
	out = append(out, s.closeText()...)
	s.truncated = finishReason == "length"
	out = append(out, s.toolEvents(s.tools.finish())...)
	status, incomplete := responsesStatus(finishReason)
	resp := responseObject(s.id, s.model, s.created, status, s.output)
	if incomplete != nil {
		resp["incomplete_details"] = incomplete
	}
	if usage != nil {
		resp["usage"] = responsesUsage(usage)
	}
	name := "response.completed"
	if status == "incomplete" {
		name = "response.incomplete"
	}
	return append(out, s.event(name, map[string]any{"response": resp}))
}

// Error returns a response.failed event for a mid-stream failure, carrying
// the output produced so far.
func (s *ResponsesStreamer) Error(code, message string) []string {
	out := s.start()
	resp := responseObject(s.id, s.model, s.created, "failed", s.output)
	resp["error"] = map[string]any{"code": code, "message": message}
	return append(out, s.event("response.failed", map[string]any{"response": resp}))
}
