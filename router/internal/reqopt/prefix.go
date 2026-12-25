package reqopt

import (
	"encoding/json"
	"hash/maphash"
	"strings"

	"llmesh/pkg/types"
)

// PrefixBlockBytes is how much prompt text one block of a prefix chain covers,
// about 250 tokens of English.
const PrefixBlockBytes = 1024

// prefixSeed makes the hashes unpredictable, so no caller can craft a prompt
// that passes for another's. Chains mean nothing outside this process.
var prefixSeed = maphash.MakeSeed()

// PrefixChain hashes the prompt in blocks. Each entry covers everything up to
// the end of its block, so two prompts share exactly the entries of the start
// they have in common. A trailing part of a block is left out.
//
// The text is laid out as chat templates commonly do, tools before messages.
// It need not match what a backend builds: it only has to change where that
// would, and stay the same where that would.
func PrefixChain(req *types.InferenceRequest) []uint64 {
	c := chainer{}
	c.h.SetSeed(prefixSeed)
	if len(req.Messages) == 0 {
		if req.Native != nil {
			c.write(req.Native.Body)
		}
		return c.chain
	}
	c.write(req.Tools)
	for _, m := range req.Messages {
		// The separators keep one field's text from passing for another's.
		c.write([]byte("\x00" + m.Role + "\x00" + m.Name + "\x00" + m.ToolCallID + "\x00"))
		c.write(m.Content)
		c.write([]byte("\x00" + m.ReasoningContent + "\x00"))
		c.write(m.ToolCalls)
	}
	return c.chain
}

type chainer struct {
	h     maphash.Hash
	n     int // bytes in the current block
	chain []uint64
}

func (c *chainer) write(b []byte) {
	for len(b) > 0 {
		k := min(len(b), PrefixBlockBytes-c.n)
		c.h.Write(b[:k])
		b, c.n = b[k:], c.n+k
		if c.n == PrefixBlockBytes {
			c.chain = append(c.chain, c.h.Sum64())
			c.n = 0
		}
	}
}

// dropSystemLines removes the lines that begin with any of prefixes from the
// system messages a request opens with.
func dropSystemLines(req *types.InferenceRequest, prefixes []string) {
	if len(prefixes) == 0 {
		return
	}
	var out []types.Message
	for i, m := range req.Messages {
		if m.Role != "system" && m.Role != "developer" {
			break
		}
		content, changed := dropLines(m.Content, prefixes)
		if !changed {
			continue
		}
		if out == nil {
			out = append(out, req.Messages...)
		}
		out[i].Content = content
	}
	if out != nil {
		req.Messages = out
	}
}

// dropLines does that for one message's content, a string or an array of
// parts, and reports whether anything was removed.
func dropLines(raw json.RawMessage, prefixes []string) (json.RawMessage, bool) {
	if s, ok := plainString(raw); ok {
		s, changed := dropLinesIn(s, prefixes)
		if !changed {
			return raw, false
		}
		b, err := json.Marshal(s)
		return b, err == nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return raw, false
	}
	any := false
	for _, p := range parts {
		s, ok := plainString(p["text"])
		if !ok {
			continue
		}
		if s, changed := dropLinesIn(s, prefixes); changed {
			b, err := json.Marshal(s)
			if err != nil {
				return raw, false
			}
			p["text"], any = b, true
		}
	}
	if !any {
		return raw, false
	}
	b, err := json.Marshal(parts)
	return b, err == nil
}

func dropLinesIn(s string, prefixes []string) (string, bool) {
	lines := strings.Split(s, "\n")
	kept := lines[:0]
	for _, line := range lines {
		drop := false
		for _, p := range prefixes {
			drop = drop || strings.HasPrefix(line, p)
		}
		if !drop {
			kept = append(kept, line)
		}
	}
	if len(kept) == len(lines) {
		return s, false
	}
	return strings.Join(kept, "\n"), true
}
