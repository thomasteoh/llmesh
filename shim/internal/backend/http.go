package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"llmesh/pkg/types"
)

var httpClient = &http.Client{Timeout: 0} // timeouts are handled by context

// ─── HTTP executor ────────────────────────────────────────────────────────────

func runHTTPBatch(ctx context.Context, spec *Spec, req *types.InferenceRequest) (BatchResult, error) {
	if err := validateURL(spec.URL); err != nil {
		return BatchResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, batchTimeout)
	defer cancel()

	var body []byte
	var endpoint string
	var err error

	native := sendsNative(spec, req)
	switch spec.Format {
	case "anthropic":
		body, err = anthropicRequestBody(spec, req, false)
		endpoint = joinURL(spec.URL, "/v1/messages")
	default: // "openai"
		body, err = buildOpenAIBody(req, false)
		endpoint = joinURL(spec.URL, "/v1/chat/completions")
	}
	if err != nil {
		return BatchResult{}, fmt.Errorf("build request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return BatchResult{}, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	applyAuth(httpReq, spec)
	setBeta(httpReq, req, native)

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return BatchResult{}, fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()

	out, err := io.ReadAll(io.LimitReader(resp.Body, maxBatchOutput))
	if err != nil {
		return BatchResult{}, fmt.Errorf("read upstream response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return BatchResult{}, fmt.Errorf("upstream %d: %s", resp.StatusCode, truncate(string(out), 200))
	}

	switch spec.Format {
	case "anthropic":
		res, err := parseAnthropicBatch(out)
		if err == nil && native {
			res.Native = out
		}
		return res, err
	default:
		return parseOpenAIBatch(out)
	}
}

func runHTTPStream(ctx context.Context, spec *Spec, req *types.InferenceRequest, fn ChunkFunc) error {
	if err := validateURL(spec.URL); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, streamTimeout)
	defer cancel()

	var body []byte
	var endpoint string
	var err error

	native := sendsNative(spec, req)
	switch spec.Format {
	case "anthropic":
		body, err = anthropicRequestBody(spec, req, true)
		endpoint = joinURL(spec.URL, "/v1/messages")
	default:
		body, err = buildOpenAIBody(req, true)
		endpoint = joinURL(spec.URL, "/v1/chat/completions")
	}
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	applyAuth(httpReq, spec)
	setBeta(httpReq, req, native)

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("upstream %d: %s", resp.StatusCode, truncate(string(out), 200))
	}

	switch spec.Format {
	case "anthropic":
		return readAnthropicStream(resp.Body, native, fn)
	default:
		return readOpenAIStream(resp.Body, fn)
	}
}

// ─── Request builders ─────────────────────────────────────────────────────────

// openAIMessage mirrors types.Message but only includes fields the OpenAI API expects.
type openAIMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

func buildOpenAIBody(req *types.InferenceRequest, stream bool) ([]byte, error) {
	msgs := make([]openAIMessage, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = openAIMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
	}
	body := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   stream,
	}
	if stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		body["stop"] = req.Stop
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	if len(req.ToolChoice) > 0 {
		body["tool_choice"] = req.ToolChoice
	}
	for k, v := range req.Params {
		if _, set := body[k]; !set {
			body[k] = v
		}
	}
	return json.Marshal(body)
}

// ─── Response parsers ─────────────────────────────────────────────────────────

func parseOpenAIBatch(out []byte) (BatchResult, error) {
	var r struct {
		Choices []struct {
			Message struct {
				Content          string          `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return BatchResult{}, fmt.Errorf("parse openai response: %w", err)
	}
	if len(r.Choices) == 0 {
		return BatchResult{}, fmt.Errorf("openai response has no choices")
	}
	fr := r.Choices[0].FinishReason
	if fr == "" {
		fr = "stop"
	}
	return BatchResult{
		Content:      r.Choices[0].Message.Content,
		Reasoning:    r.Choices[0].Message.ReasoningContent,
		ToolCalls:    r.Choices[0].Message.ToolCalls,
		FinishReason: fr,
	}, nil
}

func parseAnthropicBatch(out []byte) (BatchResult, error) {
	var r struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      *anthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return BatchResult{}, fmt.Errorf("parse anthropic response: %w", err)
	}
	var parts, thinking []string
	var tools []openAIToolCall
	for _, c := range r.Content {
		switch c.Type {
		case "thinking":
			thinking = append(thinking, c.Thinking)
		case "tool_use":
			args := "{}"
			if len(c.Input) > 0 {
				args = string(c.Input)
			}
			tools = append(tools, newOpenAIToolCall(len(tools), c.ID, c.Name, args))
		case "text":
			parts = append(parts, c.Text)
		}
	}
	fr := openAIFinishReason(r.StopReason)
	var toolJSON json.RawMessage
	if len(tools) > 0 {
		toolJSON, _ = json.Marshal(tools)
	}
	res := BatchResult{
		Content:      strings.Join(parts, ""),
		Reasoning:    strings.Join(thinking, ""),
		ToolCalls:    toolJSON,
		FinishReason: fr,
	}
	if r.Usage != nil {
		res.Usage = r.Usage.info()
	}
	return res, nil
}

// openAIToolCall is the OpenAI tool_calls array element used to normalise tool
// calls from any upstream format into the router's internal representation.
type openAIToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func newOpenAIToolCall(index int, id, name, arguments string) openAIToolCall {
	var tc openAIToolCall
	tc.Index = index
	tc.ID = id
	tc.Type = "function"
	tc.Function.Name = name
	tc.Function.Arguments = arguments
	return tc
}

func readOpenAIStream(body io.Reader, fn ChunkFunc) error {
	finishReason := "stop"
	sawFinish := false
	doneEmitted := false
	var usage *types.UsageInfo

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLine)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			// Emit the terminal chunk here, after the usage-only chunk that
			// OpenAI sends *after* the finish_reason chunk — breaking on
			// finish_reason (as before) dropped usage entirely.
			fn(Chunk{FinishReason: finishReason, Done: true, Usage: usage})
			doneEmitted = true
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
					// Upstreams that separate thinking from the answer leave
					// content empty for the whole thinking phase, so reading
					// only content discards most of a reasoning model's output.
					ReasoningContent string          `json:"reasoning_content"`
					ToolCalls        json.RawMessage `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = &types.UsageInfo{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
			}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if fr := chunk.Choices[0].FinishReason; fr != nil && *fr != "" {
			finishReason = *fr
			sawFinish = true
		}
		delta := chunk.Choices[0].Delta.Content
		reasoning := chunk.Choices[0].Delta.ReasoningContent
		toolCalls := chunk.Choices[0].Delta.ToolCalls
		if delta != "" || reasoning != "" || len(toolCalls) > 0 {
			fn(Chunk{Delta: delta, Reasoning: reasoning, ToolCalls: toolCalls, FinishReason: finishReason})
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read upstream stream: %w", err)
	}
	if !doneEmitted {
		// The stream ended without [DONE]. If we at least saw a finish_reason
		// the response is complete enough to close out; otherwise it was
		// truncated and must surface as an error rather than a silent success.
		if !sawFinish {
			return fmt.Errorf("openai stream ended before completion")
		}
		fn(Chunk{FinishReason: finishReason, Done: true, Usage: usage})
	}
	return nil
}

// anthropicUsage is the usage object of Anthropic's message_start and
// message_delta events.
type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// readAnthropicStream turns an Anthropic event stream into chunks. Tool calls
// go out as OpenAI-style deltas while they stream: one opening the call with
// its id and name, then one per input_json_delta. With native set, each chunk
// also carries the upstream's own events since the previous chunk, so the
// router can hand an Anthropic caller the stream exactly as sent.
func readAnthropicStream(body io.Reader, native bool, fn ChunkFunc) error {
	finishReason := "stop"
	doneEmitted := false
	// Anthropic counts uncached, cache-read and cache-written input apart;
	// UsageInfo's PromptTokens is all three, with the cached parts broken out.
	var inputTokens, cacheRead, cacheCreation int
	var usage *types.UsageInfo
	// The open tool_use block, if any, and how many calls came before it.
	toolOpen, toolSentArgs := false, false
	toolCount := 0
	// Upstream events not yet attached to a chunk, in native mode.
	var raw []string
	emit := func(c Chunk) {
		if native && len(raw) > 0 {
			c.Native = strings.Join(raw, "\n\n")
			raw = raw[:0]
		}
		fn(c)
	}
	toolDelta := func(fields, function map[string]any) json.RawMessage {
		fields["index"] = toolCount
		fields["function"] = function
		b, _ := json.Marshal([]map[string]any{fields})
		return b
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLine)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		var ev struct {
			Type    string `json:"type"`
			Message *struct {
				Usage *anthropicUsage `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *anthropicUsage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		if native {
			// The event name is always the payload's type.
			raw = append(raw, "event: "+ev.Type+"\ndata: "+data)
		}
		switch ev.Type {
		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				u := ev.Message.Usage
				inputTokens, cacheRead, cacheCreation = u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens
			}
		case "content_block_start":
			if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
				toolOpen, toolSentArgs = true, false
				emit(Chunk{FinishReason: finishReason, ToolCalls: toolDelta(
					map[string]any{"id": ev.ContentBlock.ID, "type": "function"},
					map[string]any{"name": ev.ContentBlock.Name, "arguments": ""})})
			}
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			switch ev.Delta.Type {
			case "input_json_delta":
				if toolOpen && ev.Delta.PartialJSON != "" {
					toolSentArgs = true
					emit(Chunk{FinishReason: finishReason, ToolCalls: toolDelta(
						map[string]any{}, map[string]any{"arguments": ev.Delta.PartialJSON})})
				}
			case "thinking_delta":
				// An extended-thinking upstream emits these instead of text for
				// the whole thinking phase; dropping them loses that output and
				// leaves the router seeing silence from a working backend.
				emit(Chunk{Reasoning: ev.Delta.Thinking, FinishReason: finishReason})
			case "text_delta":
				emit(Chunk{Delta: ev.Delta.Text, FinishReason: finishReason})
			}
			// signature_delta and citations_delta carry nothing to convert;
			// in native mode they reach the caller with the next chunk.
		case "content_block_stop":
			if toolOpen {
				if !toolSentArgs {
					// A call with no input still needs valid JSON arguments.
					emit(Chunk{FinishReason: finishReason, ToolCalls: toolDelta(
						map[string]any{}, map[string]any{"arguments": "{}"})})
				}
				toolCount++
				toolOpen = false
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				finishReason = openAIFinishReason(ev.Delta.StopReason)
			}
			if u := ev.Usage; u != nil && u.OutputTokens > 0 {
				// message_delta counts are cumulative, and the API may
				// repeat the input counts here; take the larger of each.
				inputTokens = max(inputTokens, u.InputTokens)
				cacheRead = max(cacheRead, u.CacheReadInputTokens)
				cacheCreation = max(cacheCreation, u.CacheCreationInputTokens)
				usage = (&anthropicUsage{InputTokens: inputTokens, OutputTokens: u.OutputTokens,
					CacheReadInputTokens: cacheRead, CacheCreationInputTokens: cacheCreation}).info()
			}
		case "message_stop":
			emit(Chunk{FinishReason: finishReason, Done: true, Usage: usage})
			doneEmitted = true
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read upstream stream: %w", err)
	}
	if !doneEmitted {
		return fmt.Errorf("anthropic stream ended before message_stop")
	}
	return nil
}

// info converts Anthropic usage, whose input counts exclude the cached
// tokens, into UsageInfo, whose PromptTokens includes them.
func (u *anthropicUsage) info() *types.UsageInfo {
	prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	return &types.UsageInfo{
		PromptTokens:        prompt,
		CompletionTokens:    u.OutputTokens,
		TotalTokens:         prompt + u.OutputTokens,
		CacheReadTokens:     u.CacheReadInputTokens,
		CacheCreationTokens: u.CacheCreationInputTokens,
	}
}

func applyAuth(req *http.Request, spec *Spec) {
	if spec.Format == "anthropic" {
		req.Header.Set("anthropic-version", anthropicVersion)
	}
	switch spec.AuthType {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+spec.AuthValue)
	case "header":
		req.Header.Set(spec.AuthHeader, spec.AuthValue)
	}
}

func validateURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid backend URL %q: %w", rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("backend URL %q must use http or https scheme", rawURL)
	}
	return nil
}

func joinURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, path) {
		return base
	}
	// Avoid doubling a shared /v1 segment when the configured url already ends
	// in /v1 (the common convention, e.g. https://api.openai.com/v1).
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(path, "/v1/") {
		return base + strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
