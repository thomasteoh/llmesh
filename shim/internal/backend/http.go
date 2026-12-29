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
	"sync"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

var httpClient = &http.Client{Timeout: 0} // timeouts are handled by context

// ─── HTTP executor ────────────────────────────────────────────────────────────

// send posts req to spec's upstream and returns its answer, having turned an
// error status into an error. native reports whether the caller's own body
// was sent.
func send(ctx context.Context, spec *Spec, req *types.InferenceRequest, stream bool) (resp *http.Response, native bool, err error) {
	if err := validateURL(spec.URL); err != nil {
		return nil, false, err
	}
	native = sendsNative(spec, req)
	var body []byte
	var path string
	if spec.Format == "anthropic" {
		path = "/v1/messages"
		body, err = anthropicRequestBody(spec, req, stream)
	} else {
		path = "/v1/chat/completions"
		body, err = buildOpenAIBody(spec, req, stream)
	}
	if err != nil {
		return nil, false, fmt.Errorf("build request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.JoinURL(spec.URL, path), bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	applyAuth(httpReq, spec)
	setBeta(httpReq, req, native)

	resp, err = httpClient.Do(httpReq)
	if err != nil {
		return nil, false, fmt.Errorf("upstream request: %w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, false, upstream.ReadError(serverName, resp)
	}
	return resp, native, nil
}

// serverName is what errors call the server behind the shim.
const serverName = "upstream"

func runHTTPBatch(ctx context.Context, spec *Spec, req *types.InferenceRequest) (BatchResult, error) {
	lim := newLimit(ctx, spec, false)
	defer lim.cancel()

	resp, native, err := send(lim, spec, req, false)
	if err != nil {
		return BatchResult{}, lim.explain(err)
	}
	defer resp.Body.Close()
	out, err := readBatchBody(resp.Body)
	if err != nil {
		return BatchResult{}, lim.explain(err)
	}
	if spec.Format == "anthropic" {
		res, err := parseAnthropicBatch(out)
		if err == nil && native {
			res.Native = out
		}
		return res, err
	}
	return parseOpenAIBatch(out)
}

func readBatchBody(body io.Reader) ([]byte, error) {
	out, err := io.ReadAll(io.LimitReader(body, maxBatchOutput+1))
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	if len(out) > maxBatchOutput {
		return nil, fmt.Errorf("upstream response is over %d MiB", maxBatchOutput>>20)
	}
	return out, nil
}

func runHTTPStream(ctx context.Context, spec *Spec, req *types.InferenceRequest, fn ChunkFunc) error {
	lim := newLimit(ctx, spec, true)
	defer lim.cancel()

	resp, native, err := send(lim, spec, req, true)
	if err != nil {
		return lim.explain(err)
	}
	defer resp.Body.Close()
	body := bufio.NewReader(lim.reader(resp.Body))
	if upstream.HoldsJSON(body) {
		return lim.explain(readWhole(body, spec, fn))
	}
	if spec.Format == "anthropic" {
		err = readAnthropicStream(body, native, fn)
	} else {
		err = readOpenAIStream(body, fn)
	}
	if err != nil {
		return lim.explain(err)
	}
	upstream.Linger(body, lim.cancel)
	return nil
}

// readWhole passes on an answer an upstream sent in one piece though it was
// asked to stream, or the error it sent with a 200.
func readWhole(body io.Reader, spec *Spec, fn ChunkFunc) error {
	out, err := readBatchBody(body)
	if err != nil {
		return err
	}
	parse := parseOpenAIBatch
	if spec.Format == "anthropic" {
		parse = parseAnthropicBatch
	}
	res, err := parse(out)
	if err != nil {
		return err
	}
	fn(Chunk{Delta: res.Content, Reasoning: res.Reasoning, ToolCalls: res.ToolCalls, FinishReason: res.FinishReason, Usage: res.Usage, Done: true})
	return nil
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

// openAIParams are the settings the router passes on that OpenAI's own API
// has. The rest are llama.cpp's and similar servers', and OpenAI refuses a
// request that has any of them.
var openAIParams = map[string]bool{
	"response_format":     true,
	"seed":                true,
	"frequency_penalty":   true,
	"presence_penalty":    true,
	"logit_bias":          true,
	"reasoning_effort":    true,
	"parallel_tool_calls": true,
}

// isOpenAI reports whether the upstream is OpenAI's own API.
func isOpenAI(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && (u.Hostname() == "api.openai.com" || strings.HasSuffix(u.Hostname(), ".api.openai.com"))
}

// maxTokensField is the name to send the token limit under. OpenAI's
// reasoning models refuse max_tokens, and its other chat models take
// max_completion_tokens too. Other servers often know only max_tokens.
func maxTokensField(spec *Spec) string {
	if spec.MaxTokensField != "" {
		return spec.MaxTokensField
	}
	if isOpenAI(spec.URL) {
		return "max_completion_tokens"
	}
	return "max_tokens"
}

// warned holds the model and setting pairs noteDropped has reported.
var warned sync.Map

// noteDropped logs, once for each model and setting, that a caller's setting
// was left out because the upstream has no such thing.
func noteDropped(model, setting string) {
	if _, seen := warned.LoadOrStore(model+"\x00"+setting, true); !seen {
		logger().Warn("backend: request setting not supported by this backend, leaving it out", "model", model, "setting", setting)
	}
}

func buildOpenAIBody(spec *Spec, req *types.InferenceRequest, stream bool) ([]byte, error) {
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
		body[maxTokensField(spec)] = req.MaxTokens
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
	extra := !isOpenAI(spec.URL)
	if spec.ExtraParams != nil {
		extra = *spec.ExtraParams
	}
	for k, v := range req.Params {
		if !extra && !openAIParams[k] {
			noteDropped(req.Model, k)
			continue
		}
		if _, set := body[k]; !set {
			body[k] = v
		}
	}
	return json.Marshal(body)
}

// ─── Response parsers ─────────────────────────────────────────────────────────

func parseOpenAIBatch(out []byte) (BatchResult, error) {
	var r upstream.OpenAIResponse
	if err := json.Unmarshal(out, &r); err != nil {
		return BatchResult{}, fmt.Errorf("parse openai response: %w", err)
	}
	if err := upstream.BodyError(serverName, r.Error); err != nil {
		return BatchResult{}, err
	}
	if len(r.Choices) == 0 {
		return BatchResult{}, fmt.Errorf("openai response has no choices")
	}
	c := r.Choices[0]
	if c.FinishReason == "" {
		c.FinishReason = "stop"
	}
	return BatchResult{
		Content:      c.Message.Content,
		Reasoning:    c.Message.ReasoningContent,
		ToolCalls:    c.Message.ToolCalls,
		FinishReason: c.FinishReason,
		Usage:        upstream.AttachTimings(r.Usage.Info(), r.Timings.Info()),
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
		Error      json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return BatchResult{}, fmt.Errorf("parse anthropic response: %w", err)
	}
	if err := upstream.BodyError(serverName, r.Error); err != nil {
		return BatchResult{}, err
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
	var usage *types.UsageInfo
	var timings *types.Timings
	finish := func() {
		fn(Chunk{FinishReason: finishReason, Done: true, Usage: upstream.AttachTimings(usage, timings)})
	}

	scanner := upstream.NewLineScanner(body)
	for scanner.Scan() {
		data, ok := upstream.SSEData(scanner.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			// The terminal chunk goes out here, not with the finish_reason
			// chunk: OpenAI sends the usage after that one.
			finish()
			return nil
		}
		var chunk upstream.OpenAIChunk
		if ok, err := upstream.DecodeEvent(serverName, data, &chunk, "choices"); err != nil {
			return err
		} else if !ok {
			continue
		}
		if err := upstream.BodyError(serverName, chunk.Error); err != nil {
			return err
		}
		if u := chunk.Usage.Info(); u != nil {
			usage = u
		}
		if t := chunk.Timings.Info(); t != nil {
			timings = t
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if fr := chunk.Choices[0].FinishReason; fr != "" {
			finishReason = fr
			sawFinish = true
		}
		if d := chunk.Choices[0].Delta; d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) > 0 {
			fn(Chunk{Delta: d.Content, Reasoning: d.ReasoningContent, ToolCalls: d.ToolCalls, FinishReason: finishReason})
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read upstream stream: %w", err)
	}
	// The stream ended without [DONE]. If we at least saw a finish_reason the
	// response is complete enough to close out; otherwise it was truncated and
	// must surface as an error rather than a silent success.
	if !sawFinish {
		return fmt.Errorf("openai stream ended before completion")
	}
	finish()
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

	scanner := upstream.NewLineScanner(body)
	for scanner.Scan() {
		data, ok := upstream.SSEData(scanner.Text())
		if !ok {
			continue
		}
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
			Error json.RawMessage `json:"error"`
		}
		if ok, err := upstream.DecodeEvent(serverName, data, &ev, "delta"); err != nil {
			return err
		} else if !ok {
			continue
		}
		if err := upstream.BodyError(serverName, ev.Error); err != nil {
			return err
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
			// This ends the answer, whether or not the upstream ends the
			// response with it.
			emit(Chunk{FinishReason: finishReason, Done: true, Usage: usage})
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read upstream stream: %w", err)
	}
	return fmt.Errorf("anthropic stream ended before message_stop")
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
