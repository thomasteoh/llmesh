package upstream

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"llmesh/pkg/types"
)

// maxStreamLine bounds one line of a streamed response. A server tool's result
// or a tool call sent in one piece can run to megabytes. The buffer starts
// small and grows only for a line that needs it.
const maxStreamLine = 16 << 20

// NewLineScanner reads a streamed response line by line.
func NewLineScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), maxStreamLine)
	return s
}

// SSEData returns the payload of an event stream's data line, and false for
// any other line. The space after the colon is optional.
func SSEData(line string) (string, bool) {
	data, ok := strings.CutPrefix(line, "data:")
	return strings.TrimPrefix(data, " "), ok
}

// OpenAIDelta is the new output in one streamed chunk, or the whole message of
// a response that was not streamed.
type OpenAIDelta struct {
	Content   string          `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
	// ReasoningContent is thinking kept apart from the answer. A reasoning
	// model leaves Content empty until it starts answering, so a reader that
	// watches only Content sees nothing for what can be minutes of work.
	ReasoningContent string `json:"reasoning_content"`
}

// UnmarshalJSON also takes content sent as a list of parts, and reads an
// empty tool_calls as none: some servers send null or [] with every chunk,
// and a call is output, after which a failed request is not retried.
func (d *OpenAIDelta) UnmarshalJSON(b []byte) error {
	var in struct {
		Content          json.RawMessage `json:"content"`
		ToolCalls        json.RawMessage `json:"tool_calls"`
		ReasoningContent string          `json:"reasoning_content"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return fmt.Errorf("message: %v", err)
	}
	*d = OpenAIDelta{ReasoningContent: in.ReasoningContent}
	if !types.NoToolCalls(in.ToolCalls) {
		d.ToolCalls = in.ToolCalls
	}
	if len(in.Content) == 0 || in.Content[0] != '[' {
		if len(in.Content) == 0 {
			return nil
		}
		if err := json.Unmarshal(in.Content, &d.Content); err != nil {
			return fmt.Errorf("message content: %v", err)
		}
		return nil
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(in.Content, &parts); err != nil {
		return fmt.Errorf("message content: %v", err)
	}
	for _, p := range parts {
		d.Content += p.Text
	}
	return nil
}

// OpenAIChunk is one event of a chat completion stream.
type OpenAIChunk struct {
	Choices []struct {
		Delta        OpenAIDelta `json:"delta"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage   *OpenAIUsage    `json:"usage"`
	Timings *LlamaTimings   `json:"timings"`
	Error   json.RawMessage `json:"error"`
}

// OpenAIResponse is a chat completion that was not streamed.
type OpenAIResponse struct {
	Choices []struct {
		Message      OpenAIDelta `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage   *OpenAIUsage    `json:"usage"`
	Timings *LlamaTimings   `json:"timings"`
	Error   json.RawMessage `json:"error"`
}

// OpenAIUsage is a chat completion's usage object.
type OpenAIUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		// CachedTokens counts prompt tokens served from a warm cache.
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// Info maps u onto the internal type. Nil, for a server that reported no
// usage, stays nil.
func (u *OpenAIUsage) Info() *types.UsageInfo {
	if u == nil {
		return nil
	}
	return &types.UsageInfo{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
		CacheReadTokens:  u.PromptTokensDetails.CachedTokens,
	}
}

// LlamaTimings is llama.cpp's timings object, which sits beside usage. Only
// the fields the router needs are read.
type LlamaTimings struct {
	PromptN     int     `json:"prompt_n"`
	PromptMS    float64 `json:"prompt_ms"`
	PredictedN  int     `json:"predicted_n"`
	PredictedMS float64 `json:"predicted_ms"`
}

// Info maps t onto the internal type, giving nil when it is absent or empty.
func (t *LlamaTimings) Info() *types.Timings {
	if t == nil {
		return nil
	}
	out := types.Timings(*t)
	if !out.Usable() {
		return nil
	}
	return &out
}

// AttachTimings hangs timings off usage so both reach the router on the final
// chunk.
//
// A nil usage is returned untouched, dropping the timings. Downstream, nil
// usage is the signal that the backend reported no token counts: the translate
// layer omits the usage object entirely, and the router skips usage
// accounting. A bare UsageInfo synthesised just to carry timings would defeat
// both, publishing zero counts to callers and booking a zero-token request.
func AttachTimings(usage *types.UsageInfo, t *types.Timings) *types.UsageInfo {
	if usage != nil && t != nil {
		usage.Timings = t
	}
	return usage
}
