package translate

import (
	"encoding/json"

	"github.com/google/uuid"
)

// toolCall is one complete OpenAI-format tool call.
type toolCall struct {
	ID   string
	Name string
	Args string // raw JSON arguments string
}

// ToolCalls assembles complete tool calls from the OpenAI tool_calls deltas a
// worker sends. llama.cpp streams a call in pieces: the first delta for an
// index carries its id and name, later ones only fragments of the arguments
// string. A non-streaming answer, or the shim, sends whole calls instead. Both
// merge the same way: by index when the delta has one, by id otherwise.
// The zero value is ready to use.
type ToolCalls struct {
	calls   []toolCall
	byIndex map[int]int // delta index -> position in calls
}

type toolCallDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Add merges one tool_calls delta array. Malformed input is ignored: the
// caller treats missing tool calls as the safe default.
func (a *ToolCalls) Add(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var deltas []toolCallDelta
	if err := json.Unmarshal(raw, &deltas); err != nil {
		return
	}
	for _, d := range deltas {
		pos := -1
		if d.Index != nil {
			if p, ok := a.byIndex[*d.Index]; ok {
				pos = p
			}
		} else if d.ID != "" {
			for i := range a.calls {
				if a.calls[i].ID == d.ID {
					pos = i
					break
				}
			}
		}
		if pos < 0 {
			pos = len(a.calls)
			a.calls = append(a.calls, toolCall{})
			if d.Index != nil {
				if a.byIndex == nil {
					a.byIndex = map[int]int{}
				}
				a.byIndex[*d.Index] = pos
			}
		}
		c := &a.calls[pos]
		if c.ID == "" {
			c.ID = d.ID
		}
		if c.Name == "" {
			c.Name = d.Function.Name
		}
		c.Args += d.Function.Arguments
	}
}

// Len reports how many tool calls have been seen.
func (a *ToolCalls) Len() int { return len(a.calls) }

// Calls returns the assembled calls. A call the backend sent without an id is
// given one, since Anthropic and Responses callers need an id to answer it.
func (a *ToolCalls) Calls() []toolCall {
	for i := range a.calls {
		if a.calls[i].ID == "" {
			a.calls[i].ID = "call_" + uuid.NewString()[:24]
		}
	}
	return a.calls
}

// JSON renders the assembled calls as an OpenAI message tool_calls array, or
// nil when there are none.
func (a *ToolCalls) JSON() json.RawMessage {
	if len(a.calls) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(a.calls))
	for _, c := range a.Calls() {
		out = append(out, map[string]any{
			"id":   c.ID,
			"type": "function",
			"function": map[string]any{
				"name":      c.Name,
				"arguments": c.Args,
			},
		})
	}
	return mustMarshal(out)
}

// Reset discards everything, for a retried attempt.
func (a *ToolCalls) Reset() {
	a.calls = nil
	a.byIndex = nil
}

// parseOpenAIToolCalls assembles a complete tool_calls array (or a sequence of
// deltas already concatenated into one) into calls.
func parseOpenAIToolCalls(raw json.RawMessage) []toolCall {
	var a ToolCalls
	a.Add(raw)
	return a.Calls()
}
