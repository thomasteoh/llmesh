package translate

import (
	"encoding/json"
	"fmt"
	"time"

	"llmesh/pkg/types"
)

// --- Inbound translators ---

type openAIMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

type openAIRequest struct {
	Model               string          `json:"model"`
	Messages            []openAIMessage `json:"messages"`
	MaxTokens           int             `json:"max_tokens"`
	MaxCompletionTokens int             `json:"max_completion_tokens"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	Stop                json.RawMessage `json:"stop"`
	Stream              bool            `json:"stream"`
	Tools               json.RawMessage `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
}

// OpenAIInbound converts an OpenAI chat completions body to an InferenceRequest.
// The internal form is this API's, so messages pass through as they are,
// except that the newer "developer" role becomes "system", which every
// backend accepts.
func OpenAIInbound(body []byte) (*types.InferenceRequest, error) {
	var r openAIRequest
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("openai parse: %w", err)
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, fmt.Errorf("openai parse: %w", err)
	}
	maxTokens := r.MaxTokens
	if maxTokens == 0 {
		// Current OpenAI SDKs send max_completion_tokens; max_tokens is
		// deprecated there but is what llama.cpp and the shim read.
		maxTokens = r.MaxCompletionTokens
	}
	req := &types.InferenceRequest{
		Model:       r.Model,
		MaxTokens:   maxTokens,
		Temperature: r.Temperature,
		TopP:        r.TopP,
		Stop:        parseStop(r.Stop),
		Stream:      r.Stream,
		SourceFmt:   "openai",
		Tools:       r.Tools,
		ToolChoice:  r.ToolChoice,
		Params:      collectParams(all),
	}
	for _, m := range r.Messages {
		role := m.Role
		if role == "developer" {
			role = "system"
		}
		req.Messages = append(req.Messages, types.Message{
			Role:       role,
			Content:    m.Content,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		})
	}
	return req, nil
}

// parseStop normalises the OpenAI "stop" field, which may be a single string or
// an array of strings, into a string slice. Returns nil when absent.
func parseStop(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if one == "" {
			return nil
		}
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return many
	}
	return nil
}

// mustMarshal marshals v to JSON and panics if it fails.
// Used for SSE formatters where the payload shape is fixed and marshal failure is a programmer error.
func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("translate: marshal error: %v", err))
	}
	return b
}

// nowUnix is overridable in tests; the created timestamp is otherwise wall-clock.
var nowUnix = func() int64 { return time.Now().Unix() }

// --- Outbound SSE formatters ---

type openAIChunkChoice struct {
	Index        int         `json:"index"`
	Delta        openAIDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"`
}

type openAIDelta struct {
	Content string `json:"content,omitempty"`
	// ReasoningContent is the field name llama.cpp, vLLM and DeepSeek all use
	// for thinking streamed alongside the answer, so callers that render it
	// already know to look here.
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        json.RawMessage `json:"tool_calls,omitempty"`
}

// OpenAISSEChunk formats a ChunkMsg as an OpenAI SSE line (without trailing newlines).
func OpenAISSEChunk(requestID, model string, chunk types.ChunkMsg) string {
	var finishReason *string
	if chunk.Done && chunk.FinishReason != "" {
		finishReason = &chunk.FinishReason
	}
	delta := openAIDelta{Content: chunk.Delta, ReasoningContent: chunk.ReasoningDelta}
	if len(chunk.ToolCallsDelta) > 0 {
		delta.ToolCalls = chunk.ToolCallsDelta
	}
	payload := map[string]any{
		"id":      requestID,
		"object":  "chat.completion.chunk",
		"created": nowUnix(),
		"model":   model,
		"choices": []openAIChunkChoice{{
			Index:        0,
			Delta:        delta,
			FinishReason: finishReason,
		}},
	}
	if chunk.Usage != nil {
		payload["usage"] = openAIUsage(chunk.Usage)
	}
	b, _ := json.Marshal(payload)
	return "data: " + string(b)
}

// openAIUsage renders UsageInfo in OpenAI chat-completions shape, nesting the
// cached prompt-token count under prompt_tokens_details only when the backend
// reported one. Omitting it otherwise keeps output byte-identical for backends
// that do not do prompt caching.
func openAIUsage(u *types.UsageInfo) map[string]any {
	m := map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.TotalTokens,
	}
	if u.CacheReadTokens > 0 {
		m["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadTokens}
	}
	return m
}

// anthropicUsage renders UsageInfo in Anthropic shape, adding cache_read /
// cache_creation input-token counts only when the backend reported them.
func anthropicUsage(u *types.UsageInfo) map[string]any {
	m := map[string]any{
		"input_tokens":  anthropicInputTokens(u),
		"output_tokens": u.CompletionTokens,
	}
	if u.CacheReadTokens > 0 {
		m["cache_read_input_tokens"] = u.CacheReadTokens
	}
	if u.CacheCreationTokens > 0 {
		m["cache_creation_input_tokens"] = u.CacheCreationTokens
	}
	return m
}

// anthropicInputTokens is the prompt tokens neither read from nor written to
// the cache. Anthropic counts the three apart and clients add them up, while
// PromptTokens includes the cached ones, so reporting it whole would count
// them twice.
func anthropicInputTokens(u *types.UsageInfo) int {
	return max(u.PromptTokens-u.CacheReadTokens-u.CacheCreationTokens, 0)
}

// OpenAISSEDone returns the terminal SSE line for OpenAI streaming.
func OpenAISSEDone() string {
	return "data: [DONE]"
}

// OpenAISSEError returns an OpenAI-shaped error event for a mid-stream failure.
// Emit it followed by OpenAISSEDone so the client sees a typed error and a
// clean stream terminator instead of a silently truncated stream.
func OpenAISSEError(errType, message string) string {
	return "data: " + string(mustMarshal(map[string]any{
		"error": map[string]any{"message": message, "type": errType},
	}))
}

// OpenAIFullResponse assembles a complete (non-streaming) OpenAI chat response.
// reasoning goes in reasoning_content, as it does in the streamed deltas.
func OpenAIFullResponse(requestID, model, content, reasoning, finishReason string, toolCalls json.RawMessage, usage *types.UsageInfo) map[string]any {
	message := map[string]any{"role": "assistant", "content": content}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	resp := map[string]any{
		"id":      requestID,
		"object":  "chat.completion",
		"created": nowUnix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		resp["usage"] = openAIUsage(usage)
	}
	return resp
}

// anthropicStopReason maps an OpenAI finish_reason onto the Anthropic vocabulary.
// Anthropic SDK response models reject unknown values, so an empty or unrecognised
// reason defaults to end_turn.
func anthropicStopReason(finishReason string) string {
	switch finishReason {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "stop", "", "content_filter":
		return "end_turn"
	default:
		return "end_turn"
	}
}

// AnthropicStreamer emits a spec-compliant Anthropic message stream: named
// events (event: line + data: line) covering message_start, content_block_start,
// content_block_delta, content_block_stop, message_delta, and message_stop, with
// block indices. Drive it from the streaming handler: Start once, Delta per
// chunk, Done at completion. It is used by a single request goroutine and needs
// no synchronisation.
type AnthropicStreamer struct {
	requestID    string
	model        string
	started      bool
	thinkingOpen bool
	textOpen     bool
	index        int
	tools        toolStream
	sawTools     bool
}

// NewAnthropicStreamer returns a streamer for the given request and model.
func NewAnthropicStreamer(requestID, model string) *AnthropicStreamer {
	return &AnthropicStreamer{requestID: requestID, model: model, tools: newToolStream()}
}

func sseEvent(name string, payload any) string {
	return "event: " + name + "\ndata: " + string(mustMarshal(payload))
}

// Started reports whether the streamer has written anything.
func (s *AnthropicStreamer) Started() bool { return s != nil && s.started }

// start returns the message_start event, emitted lazily before the first output.
func (s *AnthropicStreamer) start() []string {
	if s.started {
		return nil
	}
	s.started = true
	return []string{sseEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            s.requestID,
			"type":          "message",
			"role":          "assistant",
			"model":         s.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})}
}

// Delta returns the events for one chunk of streamed output. Each tool call
// becomes a tool_use block as soon as its name arrives, and its arguments
// stream as input_json_delta, so a caller sees a long call being written.
// Blocks never overlap: starting one closes the one before.
func (s *AnthropicStreamer) Delta(chunk types.ChunkMsg) []string {
	var out []string
	out = append(out, s.start()...)
	// Reasoning becomes a thinking block, which is where an Anthropic client
	// expects a model's chain of thought. Anthropic orders thinking before the
	// answer, and so does every backend that separates the two, so the block
	// closes as soon as answer text starts rather than interleaving.
	if chunk.ReasoningDelta != "" && !s.textOpen {
		if !s.thinkingOpen {
			out = append(out, s.closeBlocks()...)
			s.thinkingOpen = true
			out = append(out, s.blockStart(map[string]any{"type": "thinking", "thinking": ""}))
		}
		out = append(out, s.blockDelta(map[string]any{"type": "thinking_delta", "thinking": chunk.ReasoningDelta}))
	}
	if chunk.Delta != "" {
		if !s.textOpen {
			out = append(out, s.closeBlocks()...)
			s.textOpen = true
			out = append(out, s.blockStart(map[string]any{"type": "text", "text": ""}))
		}
		out = append(out, s.blockDelta(map[string]any{"type": "text_delta", "text": chunk.Delta}))
	}
	return append(out, s.toolEvents(s.tools.add(chunk.ToolCallsDelta))...)
}

func (s *AnthropicStreamer) blockStart(block map[string]any) string {
	return sseEvent("content_block_start", map[string]any{
		"type": "content_block_start", "index": s.index, "content_block": block,
	})
}

func (s *AnthropicStreamer) blockDelta(delta map[string]any) string {
	return sseEvent("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.index, "delta": delta,
	})
}

func (s *AnthropicStreamer) blockStop() string {
	out := sseEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.index})
	s.index++
	return out
}

// closeBlocks closes whichever block is open.
func (s *AnthropicStreamer) closeBlocks() []string {
	switch {
	case s.thinkingOpen:
		s.thinkingOpen = false
		return []string{s.blockStop()}
	case s.textOpen:
		s.textOpen = false
		return []string{s.blockStop()}
	case s.tools.open():
		return s.toolEvents(s.tools.closeOpen())
	}
	return nil
}

func (s *AnthropicStreamer) toolEvents(steps []toolStep) []string {
	var out []string
	for _, st := range steps {
		switch st.kind {
		case 'o':
			s.sawTools = true
			if s.thinkingOpen || s.textOpen {
				out = append(out, s.closeBlocks()...)
			}
			out = append(out, s.blockStart(map[string]any{
				"type": "tool_use", "id": st.call.ID, "name": st.call.Name, "input": map[string]any{},
			}))
		case 'a':
			out = append(out, s.blockDelta(map[string]any{"type": "input_json_delta", "partial_json": st.args}))
		case 'c':
			out = append(out, s.blockStop())
		}
	}
	return out
}

// Done returns the closing events: the open block's content_block_stop, any
// tool call not yet sent, then message_delta and message_stop. usage may be nil.
func (s *AnthropicStreamer) Done(finishReason string, usage *types.UsageInfo) []string {
	var out []string
	out = append(out, s.start()...) // ensure message_start even for empty output
	if s.thinkingOpen || s.textOpen {
		// A model cut off mid-thought, or one that finished its answer,
		// leaves its block open.
		out = append(out, s.closeBlocks()...)
	}
	out = append(out, s.toolEvents(s.tools.finish())...)
	stopReason := anthropicStopReason(finishReason)
	if s.sawTools {
		stopReason = "tool_use"
	}
	messageDelta := map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
	}
	if usage != nil {
		// The prompt size is only known once the worker reports usage at the
		// end, after message_start has gone out with zeros, so it goes here.
		// The API puts cumulative input_tokens in message_delta too, and
		// Claude Code reads it to track how full the context window is.
		u := map[string]any{
			"input_tokens":  anthropicInputTokens(usage),
			"output_tokens": usage.CompletionTokens,
		}
		if usage.CacheReadTokens > 0 {
			u["cache_read_input_tokens"] = usage.CacheReadTokens
		}
		if usage.CacheCreationTokens > 0 {
			u["cache_creation_input_tokens"] = usage.CacheCreationTokens
		}
		messageDelta["usage"] = u
	}
	out = append(out, sseEvent("message_delta", messageDelta))
	out = append(out, sseEvent("message_stop", map[string]any{"type": "message_stop"}))
	return out
}

// AnthropicErrorEvent returns a single Anthropic error event for mid-stream
// failures, so clients see a typed error instead of a truncated stream.
func AnthropicErrorEvent(errType, message string) string {
	return sseEvent("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	})
}

// AnthropicFullResponse assembles a complete non-streaming Anthropic response,
// including tool_use content blocks, mapped stop_reason, and usage.
func AnthropicFullResponse(requestID, model, content, reasoning, finishReason string, toolCalls json.RawMessage, usage *types.UsageInfo) map[string]any {
	content2 := make([]map[string]any, 0, 1)
	if reasoning != "" {
		// Thinking comes first, as in the streamed form. The signature field
		// is required by the SDK types; it is empty because no backend here
		// signs its reasoning.
		content2 = append(content2, map[string]any{"type": "thinking", "thinking": reasoning, "signature": ""})
	}
	if content != "" {
		content2 = append(content2, map[string]any{"type": "text", "text": content})
	}
	stopReason := anthropicStopReason(finishReason)
	for _, tc := range parseOpenAIToolCalls(toolCalls) {
		stopReason = "tool_use"
		input := json.RawMessage("{}")
		if tc.Args != "" {
			input = json.RawMessage(tc.Args)
		}
		content2 = append(content2, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": input,
		})
	}
	resp := map[string]any{
		"id":            requestID,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content2,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
	}
	if usage != nil {
		resp["usage"] = anthropicUsage(usage)
	}
	return resp
}
