package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"llmesh/pkg/types"
)

// anthropicVersion is the Messages API version the shim speaks. The API
// rejects requests that do not name one.
const anthropicVersion = "2023-06-01"

// The router hands every job over in OpenAI chat shape, whichever API the
// caller used, so an Anthropic upstream needs the reverse conversion: system
// messages lifted into the system field, tool calls into tool_use blocks, tool
// messages into tool_result blocks, and data-URL images into base64 sources.

type anthropicBlock map[string]any

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

// sendsNative reports whether req goes to spec's upstream as the caller sent
// it: the model is configured native and the router sent the caller's body.
func sendsNative(spec *Spec, req *types.InferenceRequest) bool {
	return spec.Native && spec.Format == "anthropic" &&
		req.Native != nil && req.Native.Format == types.NativeFormatAnthropic
}

// anthropicRequestBody is the body for an Anthropic upstream: the caller's
// own when sent natively, otherwise built from the converted messages.
func anthropicRequestBody(spec *Spec, req *types.InferenceRequest, stream bool) ([]byte, error) {
	if sendsNative(spec, req) {
		return nativeAnthropicBody(spec, req, stream)
	}
	if req.Native != nil && req.Native.Required {
		// The router only sends these to models configured native; a
		// mismatch means the config changed under a queued request.
		return nil, fmt.Errorf("this model is not configured to take Anthropic requests as sent")
	}
	return buildAnthropicBody(spec, req, stream)
}

// nativeFields are the Messages API request fields a native body keeps. The
// upstream acts on the rest of the body with this shim's key, and the router
// has not looked at it, so a field is sent only if it is known to be safe:
// another gateway as the upstream might take one that redirects the request.
//
// Known but left out, for backend.native_fields to add: fallbacks (names
// models the router has not checked the caller may use), mcp_servers (connects
// to servers of the caller's choosing), thread (conversations kept upstream
// under a key that callers share), and billing_policy and
// fallback_credit_token (who pays).
var nativeFields = map[string]bool{
	"cache_control":          true,
	"compaction":             true,
	"container":              true,
	"context_management":     true,
	"diagnostics":            true,
	"inference_geo":          true,
	"max_tokens":             true,
	"messages":               true,
	"metadata":               true,
	"output_config":          true,
	"output_format":          true,
	"resumption":             true,
	"server_timeout_minutes": true,
	"service_tier":           true,
	"speed":                  true,
	"stop_sequences":         true,
	"system":                 true,
	"temperature":            true,
	"thinking":               true,
	"tool_choice":            true,
	"tools":                  true,
	"top_k":                  true,
	"top_p":                  true,
}

// nativeAnthropicBody is the caller's body, less any field that is neither in
// nativeFields nor allowed by the config, and with the two fields the router
// decides set from the job: model, which may have been an alias, and stream.
func nativeAnthropicBody(spec *Spec, req *types.InferenceRequest, stream bool) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(req.Native.Body, &body); err != nil {
		return nil, fmt.Errorf("native body: %w", err)
	}
	for k := range body {
		if nativeFields[k] || slices.Contains(spec.NativeFields, k) {
			continue
		}
		delete(body, k)
		// Only a name the API has is worth a warning of its own; the rest are
		// whatever the caller made up, and would grow the log without limit.
		switch k {
		case "model", "stream":
		case "fallbacks", "mcp_servers", "thread", "billing_policy", "fallback_credit_token":
			noteDropped(req.Model, k)
		default:
			noteDropped(req.Model, "(unknown field)")
		}
	}
	body["model"] = mustJSON(req.Model)
	body["stream"] = mustJSON(stream)
	return json.Marshal(body)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// setBeta forwards the caller's anthropic-beta features with a native body,
// which may depend on them. A converted body uses none.
func setBeta(r *http.Request, req *types.InferenceRequest, native bool) {
	if native && len(req.Native.Beta) > 0 {
		r.Header.Set("anthropic-beta", strings.Join(req.Native.Beta, ","))
	}
}

func buildAnthropicBody(spec *Spec, req *types.InferenceRequest, stream bool) ([]byte, error) {
	var system []string
	var msgs []anthropicMessage
	// add appends blocks as role, joining them onto the previous message when
	// it has the same role: Anthropic requires turns to alternate, and the
	// results of several tool calls must share one user turn.
	add := func(role string, blocks ...anthropicBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
			return
		}
		msgs = append(msgs, anthropicMessage{Role: role, Content: blocks})
	}

	for i, m := range req.Messages {
		switch m.Role {
		case "system", "developer":
			text, err := plainText(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			if text != "" {
				system = append(system, text)
			}
		case "user":
			blocks, err := anthropicContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			add("user", blocks...)
		case "assistant":
			blocks, err := anthropicContent(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			calls, err := anthropicToolUses(m.ToolCalls)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			add("assistant", append(blocks, calls...)...)
		case "tool":
			text, err := plainText(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			add("user", anthropicBlock{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": text})
		default:
			return nil, fmt.Errorf("messages[%d]: role %q is not supported", i, m.Role)
		}
	}

	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = spec.DefaultMaxTokens
	}
	if maxTokens == 0 {
		maxTokens = 4096
	}
	body := map[string]any{
		"model":      req.Model,
		"messages":   msgs,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	for k, v := range req.Params {
		switch k {
		case "top_k":
			body["top_k"] = v
		case "parallel_tool_calls": // goes into tool_choice, below
		case "response_format":
			if schema := jsonSchema(v); schema != nil {
				body["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}
				continue
			}
			if string(v) != `{"type":"text"}` {
				noteDropped(req.Model, k)
			}
		default:
			noteDropped(req.Model, k)
		}
	}
	if len(req.Stop) > 0 {
		body["stop_sequences"] = req.Stop
	}

	var tools []anthropicBlock
	if len(req.Tools) > 0 {
		var err error
		if tools, err = anthropicTools(req.Tools); err != nil {
			return nil, err
		}
		body["tools"] = tools
	}
	if choice, err := anthropicToolChoice(req.ToolChoice, req.Params["parallel_tool_calls"]); err != nil {
		return nil, err
	} else if choice != nil {
		body["tool_choice"] = choice
	}

	// Prompt-cache breakpoints on the tools, the system prompt, and the
	// newest message. Callers' own cache_control markers do not survive the
	// trip through the router's OpenAI-shaped form, and without these every
	// turn of an agent conversation would pay full price for the same prefix.
	ephemeral := map[string]any{"type": "ephemeral"}
	if len(tools) > 0 {
		tools[len(tools)-1]["cache_control"] = ephemeral
	}
	if len(system) > 0 {
		body["system"] = []anthropicBlock{{
			"type": "text", "text": strings.Join(system, "\n\n"), "cache_control": ephemeral,
		}}
	}
	if n := len(msgs); n > 0 {
		last := msgs[n-1].Content
		last[len(last)-1]["cache_control"] = ephemeral
	}
	return json.Marshal(body)
}

// jsonSchema is the schema of an OpenAI response_format of type json_schema,
// or nil for any other. Anthropic has no counterpart to json_object, which
// asks for JSON of no particular shape.
func jsonSchema(format json.RawMessage) json.RawMessage {
	var f struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(format, &f) != nil || f.Type != "json_schema" {
		return nil
	}
	return f.JSONSchema.Schema
}

// plainText flattens content that must be text in Anthropic's API (system
// prompts, tool results): a string, or an array of text parts.
func plainText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", fmt.Errorf("content must be a string or an array of parts")
	}
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("content part %q is not supported here", p.Type)
		}
		texts = append(texts, p.Text)
	}
	return strings.Join(texts, "\n"), nil
}

// anthropicContent converts message content, a string or an array of text and
// image_url parts, into Anthropic blocks. Empty text yields no block, since the
// API rejects empty text blocks.
func anthropicContent(raw json.RawMessage) ([]anthropicBlock, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil, nil
		}
		return []anthropicBlock{{"type": "text", "text": s}}, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of parts")
	}
	var out []anthropicBlock
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				out = append(out, anthropicBlock{"type": "text", "text": p.Text})
			}
		case "image_url":
			if p.ImageURL == nil {
				return nil, fmt.Errorf("image_url part has no url")
			}
			out = append(out, anthropicBlock{"type": "image", "source": imageSource(p.ImageURL.URL)})
		default:
			return nil, fmt.Errorf("content part %q is not supported by an anthropic upstream", p.Type)
		}
	}
	return out, nil
}

// imageSource turns a data: URL into a base64 source and anything else into a
// url source.
func imageSource(url string) map[string]any {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		if meta, data, ok := strings.Cut(rest, ","); ok {
			if mediaType, ok := strings.CutSuffix(meta, ";base64"); ok {
				return map[string]any{"type": "base64", "media_type": mediaType, "data": data}
			}
		}
	}
	return map[string]any{"type": "url", "url": url}
}

func anthropicToolUses(raw json.RawMessage) ([]anthropicBlock, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var calls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, fmt.Errorf("tool_calls: %w", err)
	}
	out := make([]anthropicBlock, 0, len(calls))
	for _, c := range calls {
		input := json.RawMessage(c.Function.Arguments)
		if !json.Valid(input) {
			// A model that produced broken arguments still made the call;
			// Anthropic requires an object, so send an empty one.
			input = json.RawMessage("{}")
		}
		out = append(out, anthropicBlock{"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": input})
	}
	return out, nil
}

func anthropicTools(raw json.RawMessage) ([]anthropicBlock, error) {
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	out := make([]anthropicBlock, 0, len(tools))
	for _, t := range tools {
		if t.Type != "function" {
			return nil, fmt.Errorf("tool type %q is not supported", t.Type)
		}
		schema := t.Function.Parameters
		if len(schema) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		b := anthropicBlock{"name": t.Function.Name, "input_schema": schema}
		if t.Function.Description != "" {
			b["description"] = t.Function.Description
		}
		out = append(out, b)
	}
	return out, nil
}

// anthropicToolChoice maps an OpenAI tool_choice, and parallel_tool_calls, onto
// Anthropic's tool_choice. It returns nil when neither was set.
func anthropicToolChoice(raw, parallel json.RawMessage) (map[string]any, error) {
	var choice map[string]any
	if len(raw) > 0 && string(raw) != "null" {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			switch s {
			case "auto":
				choice = map[string]any{"type": "auto"}
			case "required":
				choice = map[string]any{"type": "any"}
			case "none":
				choice = map[string]any{"type": "none"}
			default:
				return nil, fmt.Errorf("tool_choice %q is not supported", s)
			}
		} else {
			var fc struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(raw, &fc); err != nil || fc.Function.Name == "" {
				return nil, fmt.Errorf("tool_choice must be auto, required, none, or a function")
			}
			choice = map[string]any{"type": "tool", "name": fc.Function.Name}
		}
	}
	if string(parallel) == "false" {
		if choice == nil {
			choice = map[string]any{"type": "auto"}
		}
		if choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
	}
	return choice, nil
}

// openAIFinishReason maps an Anthropic stop_reason onto the OpenAI vocabulary
// the router and its callers use.
func openAIFinishReason(stopReason string) string {
	switch stopReason {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default: // end_turn, stop_sequence, pause_turn, ""
		return "stop"
	}
}
