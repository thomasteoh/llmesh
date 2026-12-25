package reqopt

import (
	"encoding/json"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

func shared(a, b []uint64) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func TestPrefixChain(t *testing.T) {
	sys := msg("system", strings.Repeat("s", 5000))
	first := &types.InferenceRequest{Messages: []types.Message{sys, msg("user", strings.Repeat("a", 3000))}}
	next := &types.InferenceRequest{Messages: append(append([]types.Message{}, first.Messages...),
		msg("assistant", "ok"), msg("user", strings.Repeat("b", 3000)))}
	other := &types.InferenceRequest{Messages: []types.Message{sys, msg("user", strings.Repeat("c", 3000))}}

	a := PrefixChain(first)
	if len(a) != 7 { // about 8,000 bytes
		t.Fatalf("chain has %d blocks", len(a))
	}
	if n := shared(a, PrefixChain(next)); n != len(a) {
		t.Errorf("the next turn shares %d of %d blocks", n, len(a))
	}
	if n := shared(a, PrefixChain(other)); n != 4 {
		t.Errorf("another conversation shares %d blocks of the system prompt, want 4", n)
	}
	tools := *first
	tools.Tools = json.RawMessage(`[{"type":"function"}]`)
	if n := shared(a, PrefixChain(&tools)); n != 0 {
		t.Errorf("different tools still share %d blocks", n)
	}
	if got := PrefixChain(&types.InferenceRequest{Messages: []types.Message{msg("user", "hi")}}); len(got) != 0 {
		t.Errorf("a short prompt has %d blocks", len(got))
	}
	native := func(body string) []uint64 {
		return PrefixChain(&types.InferenceRequest{Native: &types.NativeRequest{Body: json.RawMessage(body)}})
	}
	long := strings.Repeat("x", 4000)
	if n := shared(native(long+"1"+long), native(long+"2"+long)); n != 3 {
		t.Errorf("requests in the caller's own format share %d blocks, want 3", n)
	}
}

func TestClean_DropSystemLines(t *testing.T) {
	parts := json.RawMessage(`[{"type":"text","text":"x-id: 7\nkeep"},{"type":"image_url","image_url":{"url":"u"}}]`)
	orig := []types.Message{
		msg("system", "x-id: 42;\nBe brief.\n see x-id: 1"),
		{Role: "system", Content: parts},
		msg("user", "x-id: mine"),
	}
	req := &types.InferenceRequest{Messages: orig}
	Clean(req, types.RequestOptimization{DropSystemLines: []string{"x-id:"}})
	if got := contentOf(t, req.Messages[0]); got != "Be brief.\n see x-id: 1" {
		t.Errorf("system = %q", got)
	}
	if got := string(req.Messages[1].Content); strings.Contains(got, "x-id") || !strings.Contains(got, `"url":"u"`) {
		t.Errorf("parts = %s", got)
	}
	if got := contentOf(t, req.Messages[2]); got != "x-id: mine" {
		t.Errorf("user message changed: %q", got)
	}
	if got := contentOf(t, orig[0]); !strings.HasPrefix(got, "x-id") {
		t.Error("the caller's slice was changed")
	}
}
