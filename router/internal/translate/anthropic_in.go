package translate

import (
	"encoding/json"
	"fmt"
	"strings"

	"llmesh/pkg/types"
)

// Anthropic Messages requests are converted into the internal OpenAI chat
// shape, because that is what llama.cpp and the shim's OpenAI-format upstreams
// read: tool definitions, tool_use and tool_result blocks, and images all have
// different shapes in the two APIs. Blocks with no OpenAI equivalent are
// either dropped where losing them is harmless (redacted_thinking, which only
// Anthropic can read) or rejected with an error naming the block, so a request never
// reaches a model silently missing part of its prompt.

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicRequest struct {
	Model         string             `json:"model"`
	System        json.RawMessage    `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	MaxTokens     int                `json:"max_tokens"`
	Temperature   *float64           `json:"temperature"`
	TopP          *float64           `json:"top_p"`
	TopK          json.RawMessage    `json:"top_k"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Stream        bool               `json:"stream"`
	Tools         []anthropicTool    `json:"tools,omitempty"`
	ToolChoice    json.RawMessage    `json:"tool_choice,omitempty"`
	Thinking      *struct {
		Type string `json:"type"`
	} `json:"thinking"`
	OutputConfig struct {
		Format *anthropicFormat `json:"format"`
	} `json:"output_config"`
	// OutputFormat is where the format went before output_config.
	OutputFormat *anthropicFormat `json:"output_format"`
}

type anthropicFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

type anthropicTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicBlock struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	Source *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
	Thinking string `json:"thinking"`
	// tool_use
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
	// tool_result
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// contentPart is an OpenAI chat content part.
type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

// MarshalJSON keeps an empty text, which a text part may not leave out.
func (p contentPart) MarshalJSON() ([]byte, error) {
	if p.Type == "text" {
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{p.Type, p.Text})
	}
	type plain contentPart
	return json.Marshal(plain(p))
}

type imageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// AnthropicInbound converts an Anthropic messages body to an InferenceRequest.
func AnthropicInbound(body []byte) (*types.InferenceRequest, error) {
	r, req, err := anthropicParse(body)
	if err != nil {
		return nil, err
	}
	if err := anthropicConvert(r, req); err != nil {
		return nil, err
	}
	return req, nil
}

// AnthropicInboundNative is AnthropicInbound that also keeps the body as sent,
// for workers that take Anthropic's format verbatim. A body that parses but
// cannot be converted (a document block, a server tool) is not an error here:
// it comes back with no messages and Native.Required set, for the router to
// send to such a worker or refuse with Native.Reason if there is none.
func AnthropicInboundNative(body []byte, beta []string) (*types.InferenceRequest, error) {
	r, req, err := anthropicParse(body)
	if err != nil {
		return nil, err
	}
	req.Native = &types.NativeRequest{Format: types.NativeFormatAnthropic, Body: body, Beta: beta}
	if err := anthropicConvert(r, req); err != nil {
		req.Messages, req.Tools, req.ToolChoice, req.Params = nil, nil, nil, nil
		req.Native.Required = true
		req.Native.Reason = err.Error()
	}
	return req, nil
}

// anthropicParse decodes body and fills in the settings that need no
// conversion.
func anthropicParse(body []byte) (*anthropicRequest, *types.InferenceRequest, error) {
	var r anthropicRequest
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, nil, fmt.Errorf("anthropic parse: %w", err)
	}
	if err := checkFieldNames(body); err != nil {
		return nil, nil, fmt.Errorf("anthropic parse: %w", err)
	}
	req := &types.InferenceRequest{
		Model:       r.Model,
		MaxTokens:   r.MaxTokens,
		Temperature: r.Temperature,
		TopP:        r.TopP,
		Stop:        r.StopSequences,
		Stream:      r.Stream,
		SourceFmt:   "anthropic",
	}
	return &r, req, nil
}

// anthropicConvert converts what differs between the APIs: the prompt,
// tools, and the settings that become Params.
func anthropicConvert(r *anthropicRequest, req *types.InferenceRequest) error {
	if !isNull(r.TopK) {
		setParam(&req.Params, "top_k", r.TopK)
	}
	// thinking switches reasoning on or off. llama.cpp passes
	// chat_template_kwargs to the model's chat template, and enable_thinking
	// is the switch the Qwen3 family and others read; templates without one
	// ignore it. budget_tokens has no llama.cpp equivalent and is not sent.
	if r.Thinking != nil {
		switch r.Thinking.Type {
		case "enabled", "adaptive":
			setParam(&req.Params, "chat_template_kwargs", json.RawMessage(`{"enable_thinking":true}`))
		case "disabled":
			setParam(&req.Params, "chat_template_kwargs", json.RawMessage(`{"enable_thinking":false}`))
		}
	}

	format := r.OutputConfig.Format
	if format == nil {
		format = r.OutputFormat
	}
	// With tools, llama.cpp refuses a response format outright, so there it
	// is left out and the answer's shape is up to the model.
	if format != nil && len(r.Tools) == 0 {
		if format.Type != "json_schema" {
			return fmt.Errorf("output format type %q is not supported", format.Type)
		}
		setParam(&req.Params, "response_format", mustMarshal(map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "response", "schema": format.Schema},
		}))
	}

	if !isNull(r.System) {
		system, err := anthropicText(r.System, "system")
		if err != nil {
			return err
		}
		if system != "" {
			req.Messages = append(req.Messages, types.Message{Role: "system", Content: mustMarshal(system)})
		}
	}
	for i, m := range r.Messages {
		msgs, err := anthropicMessageToOpenAI(m)
		if err != nil {
			return fmt.Errorf("messages[%d]: %w", i, err)
		}
		req.Messages = append(req.Messages, msgs...)
	}

	if len(r.Tools) > 0 {
		tools := make([]map[string]any, 0, len(r.Tools))
		for _, t := range r.Tools {
			if t.Type != "" && t.Type != "custom" {
				return fmt.Errorf("tool %q: server tool type %q is not supported", t.Name, t.Type)
			}
			schema := t.InputSchema
			if isNull(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			fn := map[string]any{"name": t.Name, "parameters": schema}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		req.Tools = mustMarshal(tools)
	}
	if !isNull(r.ToolChoice) {
		choice, parallel, err := anthropicToolChoice(r.ToolChoice)
		if err != nil {
			return err
		}
		req.ToolChoice = choice
		if parallel != nil {
			setParam(&req.Params, "parallel_tool_calls", mustMarshal(*parallel))
		}
	}
	return nil
}

// anthropicMessageToOpenAI converts one Anthropic message. A user message
// holding tool_result blocks becomes one tool message per result, followed by
// a user message for whatever else it held; an assistant message's tool_use
// blocks become its tool_calls.
func anthropicMessageToOpenAI(m anthropicMessage) ([]types.Message, error) {
	if m.Role != "user" && m.Role != "assistant" {
		return nil, fmt.Errorf("role %q is not supported", m.Role)
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return []types.Message{{Role: m.Role, Content: m.Content}}, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(m.Content, &blocks); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of blocks")
	}

	var out []types.Message
	var parts []contentPart
	var calls []map[string]any
	var thinking []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, contentPart{Type: "text", Text: b.Text})
		case "image":
			p, err := anthropicImage(b)
			if err != nil {
				return nil, err
			}
			parts = append(parts, p)
		case "tool_use":
			if m.Role != "assistant" {
				return nil, fmt.Errorf("tool_use block in a %s message", m.Role)
			}
			args := "{}"
			if !isNull(b.Input) {
				args = string(b.Input)
			}
			calls = append(calls, map[string]any{
				"id":       b.ID,
				"type":     "function",
				"function": map[string]any{"name": b.Name, "arguments": args},
			})
		case "tool_result":
			if m.Role != "user" {
				return nil, fmt.Errorf("tool_result block in a %s message", m.Role)
			}
			text, images, err := anthropicToolResult(b.Content)
			if err != nil {
				return nil, err
			}
			if b.IsError && !strings.HasPrefix(strings.ToLower(text), "error") {
				// Chat form has no error flag, so say it in the text.
				text = strings.TrimSpace("Error: " + text)
			}
			out = append(out, types.Message{Role: "tool", ToolCallID: b.ToolUseID, Content: mustMarshal(text)})
			// OpenAI tool messages carry text only, so an image a tool returned
			// goes to the model in the user turn that follows.
			parts = append(parts, images...)
		case "thinking":
			thinking = append(thinking, b.Thinking)
		case "redacted_thinking":
			// Encrypted for Anthropic's API; nothing here can read it.
		default:
			return nil, fmt.Errorf("content block type %q is not supported", b.Type)
		}
	}

	if m.Role == "assistant" {
		msg := types.Message{Role: "assistant", ReasoningContent: strings.Join(thinking, "\n")}
		if len(parts) > 0 {
			msg.Content = partsContent(parts)
		}
		if len(calls) > 0 {
			msg.ToolCalls = mustMarshal(calls)
		}
		if msg.Content == nil && msg.ToolCalls == nil {
			msg.Content = mustMarshal("")
		}
		return append(out, msg), nil
	}
	if len(parts) > 0 || len(out) == 0 {
		out = append(out, types.Message{Role: "user", Content: partsContent(parts)})
	}
	return out, nil
}

// partsContent renders content parts as a plain string when they are all
// text, which every chat template accepts, and as a parts array otherwise.
func partsContent(parts []contentPart) json.RawMessage {
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.Type != "text" {
			return mustMarshal(parts)
		}
		texts = append(texts, p.Text)
	}
	return mustMarshal(strings.Join(texts, "\n"))
}

func anthropicImage(b anthropicBlock) (contentPart, error) {
	if b.Source == nil {
		return contentPart{}, fmt.Errorf("image block has no source")
	}
	switch b.Source.Type {
	case "base64":
		return contentPart{Type: "image_url", ImageURL: &imageURL{
			URL: "data:" + b.Source.MediaType + ";base64," + b.Source.Data,
		}}, nil
	case "url":
		return contentPart{Type: "image_url", ImageURL: &imageURL{URL: b.Source.URL}}, nil
	default:
		return contentPart{}, fmt.Errorf("image source type %q is not supported", b.Source.Type)
	}
}

// anthropicToolResult splits a tool_result's content, a string or an array of
// text and image blocks, into its text and its images.
func anthropicToolResult(raw json.RawMessage) (string, []contentPart, error) {
	if isNull(raw) {
		return "", nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", nil, fmt.Errorf("tool_result content must be a string or an array of blocks")
	}
	var texts []string
	var images []contentPart
	for _, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			p, err := anthropicImage(b)
			if err != nil {
				return "", nil, err
			}
			images = append(images, p)
		default:
			return "", nil, fmt.Errorf("tool_result block type %q is not supported", b.Type)
		}
	}
	return strings.Join(texts, "\n"), images, nil
}

// anthropicText flattens a string or an array of text blocks, as the system
// prompt may be either.
func anthropicText(raw json.RawMessage, field string) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", fmt.Errorf("%s must be a string or an array of text blocks", field)
	}
	texts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type != "text" {
			return "", fmt.Errorf("%s block type %q is not supported", field, b.Type)
		}
		texts = append(texts, b.Text)
	}
	return strings.Join(texts, "\n"), nil
}

// anthropicToolChoice maps tool_choice onto OpenAI's, returning
// parallel_tool_calls=false when the caller disabled parallel tool use.
func anthropicToolChoice(raw json.RawMessage) (json.RawMessage, *bool, error) {
	var tc struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil, nil, fmt.Errorf("tool_choice: %w", err)
	}
	var parallel *bool
	if tc.DisableParallelToolUse {
		f := false
		parallel = &f
	}
	switch tc.Type {
	case "auto":
		return mustMarshal("auto"), parallel, nil
	case "any":
		return mustMarshal("required"), parallel, nil
	case "none":
		return mustMarshal("none"), parallel, nil
	case "tool":
		return mustMarshal(map[string]any{
			"type":     "function",
			"function": map[string]any{"name": tc.Name},
		}), parallel, nil
	default:
		return nil, nil, fmt.Errorf("tool_choice type %q is not supported", tc.Type)
	}
}
