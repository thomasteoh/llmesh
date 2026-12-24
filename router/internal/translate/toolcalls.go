package translate

import (
	"encoding/json"
	"strings"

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
	calls   []*toolCallBuf
	byIndex map[int]int // delta index -> position in calls
}

// toolCallBuf is a call being assembled. Its arguments can arrive in tens of
// thousands of fragments (an agent writing a file), hence the builder.
type toolCallBuf struct {
	id, name string
	args     strings.Builder
}

func (b *toolCallBuf) call() toolCall {
	return toolCall{ID: b.id, Name: b.name, Args: b.args.String()}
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
				if a.calls[i].id == d.ID {
					pos = i
					break
				}
			}
		}
		if pos < 0 {
			pos = len(a.calls)
			a.calls = append(a.calls, &toolCallBuf{})
			if d.Index != nil {
				if a.byIndex == nil {
					a.byIndex = map[int]int{}
				}
				a.byIndex[*d.Index] = pos
			}
		}
		c := a.calls[pos]
		if c.id == "" {
			c.id = d.ID
		}
		if c.name == "" {
			c.name = d.Function.Name
		}
		c.args.WriteString(d.Function.Arguments)
	}
}

// Len reports how many tool calls have been seen.
func (a *ToolCalls) Len() int { return len(a.calls) }

// Calls returns the assembled calls. A call the backend sent without an id is
// given one, since Anthropic and Responses callers need an id to answer it.
func (a *ToolCalls) Calls() []toolCall {
	if len(a.calls) == 0 {
		return nil
	}
	out := make([]toolCall, len(a.calls))
	for i := range a.calls {
		a.ensureID(i)
		out[i] = a.calls[i].call()
	}
	return out
}

func (a *ToolCalls) ensureID(i int) {
	if a.calls[i].id == "" {
		a.calls[i].id = "call_" + uuid.NewString()[:24]
	}
}

// toolStep is one thing a streamer emits for a tool call: open it, append
// to its arguments, or close it.
type toolStep struct {
	kind byte // 'o' open, 'a' arguments, 'c' close
	pos  int  // the call's position, 0-based in arrival order
	call toolCall
	args string // for 'a': the argument text to append
}

// toolStream emits tool calls while they are still arriving, one at a time:
// a call opens once its name is known, streams its arguments as they come,
// and closes when the next call opens or the response ends. Anthropic and
// Responses callers see a call being written instead of waiting for the end.
//
// Backends send calls one after another (all of call 0, then call 1), which
// is what this relies on: arguments for a call that has already closed cannot
// be sent, so a backend that interleaved calls would leave the earlier one
// short. None of llama.cpp, vLLM, OpenAI or the shim does.
type toolStream struct {
	calls ToolCalls
	cur   int // position of the open call; -1 when none is open
	next  int // calls before next have been opened
	sent  int // bytes of the open call's arguments already emitted
}

func newToolStream() toolStream { return toolStream{cur: -1} }

// open reports whether a call is open, so a streamer can close it before
// starting a different kind of block.
func (t *toolStream) open() bool { return t.cur >= 0 }

// add merges a tool_calls delta and returns the steps it makes possible.
func (t *toolStream) add(raw json.RawMessage) []toolStep {
	if len(raw) == 0 {
		return nil
	}
	t.calls.Add(raw)
	steps := t.flush()
	for t.next < len(t.calls.calls) && t.calls.calls[t.next].name != "" {
		steps = append(steps, t.openNext()...)
	}
	return steps
}

// closeOpen closes the open call, if any, after sending the rest of its
// arguments.
func (t *toolStream) closeOpen() []toolStep {
	if t.cur < 0 {
		return nil
	}
	steps := append(t.flush(), toolStep{kind: 'c', pos: t.cur, call: t.calls.calls[t.cur].call()})
	t.cur = -1
	return steps
}

// finish opens and closes whatever is left: the open call, and any call
// whose name never arrived.
func (t *toolStream) finish() []toolStep {
	var steps []toolStep
	for t.next < len(t.calls.calls) {
		steps = append(steps, t.openNext()...)
	}
	return append(steps, t.closeOpen()...)
}

func (t *toolStream) openNext() []toolStep {
	steps := t.closeOpen()
	t.cur, t.sent = t.next, 0
	t.next++
	t.calls.ensureID(t.cur)
	steps = append(steps, toolStep{kind: 'o', pos: t.cur, call: t.calls.calls[t.cur].call()})
	return append(steps, t.flush()...)
}

// flush sends the open call's arguments that have arrived since last time.
func (t *toolStream) flush() []toolStep {
	if t.cur < 0 {
		return nil
	}
	c := t.calls.calls[t.cur].call()
	if len(c.Args) <= t.sent {
		return nil
	}
	step := toolStep{kind: 'a', pos: t.cur, call: c, args: c.Args[t.sent:]}
	t.sent = len(c.Args)
	return []toolStep{step}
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
