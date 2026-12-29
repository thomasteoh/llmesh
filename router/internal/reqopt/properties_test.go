package reqopt

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

func rvSize(s string) int { return len(s)/4 + 1 }

func rvPrompt(ms []types.Message) int {
	n := 0
	for _, m := range ms {
		n += rvSize(string(m.Content)) + len(m.ToolCalls)/4
	}
	return n
}

func rvHistory(r *rand.Rand, turns int) []types.Message {
	q := func(s string) json.RawMessage { b, _ := json.Marshal(s); return b }
	ms := []types.Message{{Role: "system", Content: q(" You are \n volatile: 7\n ok ")}, {Role: "user", Content: q("do it")}}
	pool := []string{strings.Repeat("x y\n", 700), `{ "a" : [ 1, 2.50, "s  s" ] }` + strings.Repeat(" ", 30), "", strings.Repeat("log  line\n", 400), "[" + strings.Repeat("1, ", 1500) + "1]"}
	for i := 0; i < turns; i++ {
		n := 1 + r.Intn(2)
		var calls []map[string]any
		for k := 0; k < n; k++ {
			calls = append(calls, map[string]any{"id": fmt.Sprintf("c%d_%d", i, k), "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}})
		}
		b, _ := json.Marshal(calls)
		ms = append(ms, types.Message{Role: "assistant", ToolCalls: b})
		for k := 0; k < n; k++ {
			s := pool[r.Intn(len(pool))]
			if r.Intn(2) == 0 {
				s += fmt.Sprint(r.Int())
			}
			c := q(s)
			if r.Intn(4) == 0 {
				c, _ = json.Marshal([]map[string]string{{"type": "text", "text": s}})
			}
			ms = append(ms, types.Message{Role: "tool", ToolCallID: fmt.Sprintf("c%d_%d", i, k), Content: c})
		}
		if r.Intn(4) == 0 {
			ms = append(ms, types.Message{Role: "assistant", Content: q("  ")}, types.Message{Role: "user", Content: q("next ")})
		}
	}
	return ms
}

func rvRun(ms []types.Message, o types.RequestOptimization, window int) []types.Message {
	req := &types.InferenceRequest{Messages: append([]types.Message(nil), ms...)}
	Clean(req, o)
	TrimContext(req, o, window, rvPrompt(req.Messages), rvSize)
	return req.Messages
}

func rvKey(m types.Message) string { b, _ := json.Marshal(m); return string(b) }

func TestReqoptProperties(t *testing.T) {
	const n = 250
	changes, steps := 0, 0
	for seed := 0; seed < n; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		o := types.RequestOptimization{CleanRequests: r.Intn(2) == 0, CleanAggressive: r.Intn(2) == 0, ClearOldResults: r.Intn(2) == 0,
			DedupResults: r.Intn(2) == 0, CompactJSON: r.Intn(2) == 0, OptimizationTuning: types.DefaultOptimizationTuning()}
		if r.Intn(2) == 0 {
			o.DropSystemLines = []string{" volatile"}
		}
		o.KeepResults = r.Intn(6)
		full := rvHistory(r, 14)
		before, _ := json.Marshal(full)
		var prev []types.Message
		for end := 2; end <= len(full); end++ {
			if end < len(full) && full[end].Role == "tool" {
				continue
			}
			got := rvRun(full[:end], o, 6000)
			// pairing: every tool message answers a call in the assistant turn before it, all calls answered, in order
			var want []string
			for _, m := range got {
				if len(m.ToolCalls) > 0 {
					var cs []struct{ ID string }
					json.Unmarshal(m.ToolCalls, &cs)
					for _, c := range cs {
						want = append(want, c.ID)
					}
				} else if m.Role == "tool" {
					if len(want) == 0 || want[0] != m.ToolCallID {
						t.Fatalf("seed %d: pairing broken", seed)
					}
					want = want[1:]
				}
			}
			if len(want) != 0 {
				t.Fatalf("seed %d: unanswered calls", seed)
			}
			// idempotent
			again := rvRun(got, o, 6000)
			if !o.ClearOldResults && !o.CleanAggressive {
				for i := range got {
					if len(again) != len(got) || rvKey(again[i]) != rvKey(got[i]) {
						t.Fatalf("seed %d %+v: not idempotent at %d\n%.200s\n%.200s", seed, o, i, got[i].Content, again[i].Content)
					}
				}
			}
			// prefix-stable
			steps++
			for i := range prev {
				if i >= len(got) || rvKey(prev[i]) != rvKey(got[i]) {
					changes++
					if !o.ClearOldResults {
						t.Fatalf("seed %d: message %d changed as history grew", seed, i)
					}
					break
				}
			}
			prev = got
		}
		if after, _ := json.Marshal(full); string(after) != string(before) {
			t.Fatal("caller's messages mutated")
		}
	}
	t.Logf("%d histories, %d prefixes; clearing rewrote the prefix %d times", n, steps, changes)
}

func TestReasoningOnlyTurnDropped(t *testing.T) {
	req := &types.InferenceRequest{Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"q"`)}, {Role: "assistant", Content: json.RawMessage(`""`), ReasoningContent: "plan"}, {Role: "user", Content: json.RawMessage(`"go on"`)}}}
	Clean(req, types.RequestOptimization{CleanRequests: true})
	if len(req.Messages) != 3 {
		t.Errorf("assistant turn with reasoning removed; %d messages left", len(req.Messages))
	}
}
