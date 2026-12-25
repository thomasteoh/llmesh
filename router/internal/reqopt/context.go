package reqopt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"strings"

	"llmesh/pkg/types"
)

// Agents send their whole history with every request, and most of it is tool
// output. TrimContext can shorten that in three ways, none of which needs to
// know which tool or which caller it came from.
//
// Backends reuse the part of a prompt they have seen before, so a change early
// in the history costs a fresh evaluation of everything after it. Each step is
// therefore a pure function of the messages before it: resending a history with
// more at its end gives the same text again. Only clearing old results changes
// earlier text, and it does so rarely and in large steps.
const (
	// minRepeatBytes is the shortest result worth replacing with a reference.
	minRepeatBytes = 2048
	// minClearBytes is the shortest result worth clearing, and keepResults how
	// many of the newest are never cleared.
	minClearBytes = 1024
	keepResults   = 5

	clearedText = "[Old tool result removed to save context. Run the tool again if it is needed.]"
)

// ContextSavings is how many estimated tokens each step removed.
type ContextSavings struct {
	JSON, Cleared, Repeated int
}

// TrimContext applies the steps opts asks for to req's tool results. window is
// the context window to stay within, 0 if unknown, and prompt the size of the
// whole request; size estimates a text's tokens, as both were.
func TrimContext(req *types.InferenceRequest, opts types.RequestOptimization, window, prompt int, size func(string) int) (saved ContextSavings) {
	if !opts.CompactJSON && !opts.ClearOldResults && !opts.DedupResults {
		return saved
	}
	type result struct {
		at, tokens int
		text       string
	}
	var results []result
	for i, m := range req.Messages {
		if m.Role != "tool" {
			continue
		}
		if s, ok := textContent(m.Content); ok {
			results = append(results, result{at: i, text: s})
		}
	}
	if len(results) == 0 {
		return saved
	}
	msgs := append([]types.Message(nil), req.Messages...)
	set := func(r *result, text string) (less int) {
		b, err := json.Marshal(text)
		if err != nil {
			return 0
		}
		less = size(r.text) - size(text)
		msgs[r.at].Content, r.text = b, text
		return less
	}

	if opts.CompactJSON {
		for i := range results {
			if s, ok := compactJSON(results[i].text); ok {
				saved.JSON += set(&results[i], s)
			}
		}
	}

	cleared := 0 // results before this index have been through clearing
	if opts.ClearOldResults && window > 0 {
		limit := window * 4 / 5
		step := max(1, limit/4)
		var eligible, total = 0, prompt - saved.JSON
		for i := range results[:max(0, len(results)-keepResults)] {
			if r := &results[i]; len(r.text) >= minClearBytes {
				r.tokens = size(r.text)
				eligible += r.tokens
			}
		}
		// Whole steps only, so the cut stays put while the history grows by
		// less than one.
		if over := total - limit; over > 0 {
			target := min((over+step-1)/step, eligible/step) * step
			for ; saved.Cleared < target; cleared++ {
				if r := &results[cleared]; r.tokens > 0 {
					saved.Cleared += r.tokens
					set(r, clearedText)
				}
			}
		}
	}

	if opts.DedupResults {
		first := map[uint64]*result{}
		for i := range results {
			r := &results[i]
			if len(r.text) < minRepeatBytes {
				continue
			}
			k := maphash.String(prefixSeed, r.text)
			if f := first[k]; f != nil && f.text == r.text {
				saved.Repeated += set(r, fmt.Sprintf("[Same output as the earlier result of tool call %s.]", msgs[f.at].ToolCallID))
				continue
			}
			if msgs[r.at].ToolCallID != "" {
				first[k] = r
			}
		}
	}
	if saved != (ContextSavings{}) {
		req.Messages = msgs
	}
	return saved
}

// textContent is a message's content if it is text alone, in either form.
func textContent(raw json.RawMessage) (string, bool) {
	if s, ok := plainString(raw); ok {
		return s, true
	}
	var parts []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return "", false
	}
	texts := make([]string, len(parts))
	for i, p := range parts {
		if p.Type != "text" || p.Text == nil {
			return "", false
		}
		texts[i] = *p.Text
	}
	return strings.Join(texts, "\n"), true
}

// compactJSON removes the whitespace around the tokens of s, if s as a whole is
// a JSON object or array. Numbers, strings and key order stay as written.
func compactJSON(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if t == "" || (t[0] != '{' && t[0] != '[') {
		return "", false
	}
	var b bytes.Buffer
	if json.Compact(&b, []byte(t)) != nil || b.Len() >= len(s) {
		return "", false
	}
	return b.String(), true
}
