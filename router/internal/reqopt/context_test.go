package reqopt

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

func toolMsg(id, content string) types.Message {
	m := msg("tool", content)
	m.ToolCallID = id
	return m
}

func byteSize(s string) int { return len(s) }

// trim runs TrimContext at one token a byte, over tool results alone.
func trim(msgs []types.Message, opts types.RequestOptimization, window int) ([]types.Message, ContextSavings) {
	if opts.OptimizationTuning == (types.OptimizationTuning{}) {
		opts.OptimizationTuning = types.DefaultOptimizationTuning()
	}
	total := 0
	for _, m := range msgs {
		s, _ := textContent(m.Content)
		total += len(s)
	}
	req := &types.InferenceRequest{Messages: msgs}
	saved := TrimContext(req, opts, window, total, byteSize)
	return req.Messages, saved
}

func TestTrimContext_Repeats(t *testing.T) {
	file := strings.Repeat("a line of a file\n", 200)
	in := []types.Message{
		msg("user", file), toolMsg("1", file), toolMsg("2", file+"x"), toolMsg("3", file),
		{Role: "tool", ToolCallID: "4", Content: json.RawMessage(`[{"type":"text","text":` + string(mustJSON(file)) + `}]`)},
		{Role: "tool", ToolCallID: "5", Content: json.RawMessage(`[{"type":"image_url"}]`)},
		toolMsg("6", "short"), toolMsg("7", "short"),
	}
	before := string(in[3].Content)
	out, saved := trim(in, types.RequestOptimization{DedupResults: true}, 0)
	for i, want := range map[int]string{1: file, 2: file + "x", 3: "[Same output as the earlier result of tool call 1.]", 4: "[Same output as the earlier result of tool call 1.]", 6: "short", 7: "short"} {
		if got := contentOf(t, out[i]); got != want {
			t.Errorf("message %d = %.60q", i, got)
		}
	}
	if contentOf(t, out[0]) != file || string(out[5].Content) != string(in[5].Content) {
		t.Error("changed something other than a text tool result")
	}
	if saved.Repeated < 2*len(file)-200 {
		t.Errorf("saved %d", saved.Repeated)
	}
	if string(in[3].Content) != before {
		t.Error("the caller's messages were changed")
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestTrimContext_JSON(t *testing.T) {
	out, _ := trim([]types.Message{
		toolMsg("1", "{\n  \"b\": 1.0,\n  \"a\": \"x  y\",\n  \"n\": 12345678901234567890\n}\n"),
		toolMsg("2", "{ not json }"), toolMsg("3", "42  "), msg("user", "{ \"a\": 1 }"),
	}, types.RequestOptimization{CompactJSON: true}, 0)
	for i, want := range []string{`{"b":1.0,"a":"x  y","n":12345678901234567890}`, "{ not json }", "42  ", `{ "a": 1 }`} {
		if got := contentOf(t, out[i]); got != want {
			t.Errorf("message %d = %q, want %q", i, got, want)
		}
	}
}

// As a history grows, what was sent before must be sent the same again, or
// backends evaluate it afresh. Clearing may break that, but seldom.
func TestTrimContext_StableAsHistoryGrows(t *testing.T) {
	all := types.RequestOptimization{DedupResults: true, CompactJSON: true, ClearOldResults: true}
	const window = 100000
	var history []types.Message
	var last []types.Message
	breaks, cleared := 0, 0
	for i := range 120 {
		body := strings.Repeat(fmt.Sprintf("line of result %d\n", i%50), 150)
		if i%7 == 0 {
			body = "{\n \"k\": \"" + strings.Repeat("v", 2500) + "\"\n}"
		}
		history = append(history, msg("assistant", "next"), toolMsg(fmt.Sprint(i), body))
		out, saved := trim(history, all, window)
		if len(out) != len(history) {
			t.Fatal("messages added or removed")
		}
		if len(last) > 0 && !reflect.DeepEqual(last, out[:len(last)]) {
			breaks++
		}
		last, cleared = out, saved.Cleared
		for _, m := range out[max(0, len(out)-2*5):] {
			if m.Role == "tool" && contentOf(t, m) == clearedText {
				t.Fatalf("step %d: cleared one of the newest results", i)
			}
		}
		left := 0
		for _, m := range out {
			left += len(contentOf(t, m))
		}
		if left > window*4/5 {
			t.Fatalf("step %d: %d left, over the limit", i, left)
		}
	}
	if cleared == 0 || breaks == 0 {
		t.Fatal("nothing was cleared, so this tests nothing")
	}
	// 300 KB of results against a step of 20 KB.
	if breaks > 15 {
		t.Errorf("earlier text changed %d times in 120 turns", breaks)
	}
}

func TestTrimContext_LeavesAloneWhatFits(t *testing.T) {
	in := []types.Message{toolMsg("1", strings.Repeat("x", 5000)), toolMsg("2", "y")}
	for _, window := range []int{0, 100000} {
		if _, saved := trim(in, types.RequestOptimization{ClearOldResults: true}, window); saved != (ContextSavings{}) {
			t.Errorf("window %d: %+v", window, saved)
		}
	}
	if _, saved := trim(in, types.RequestOptimization{}, 10); saved != (ContextSavings{}) {
		t.Error("changed with every option off")
	}
}

func TestTrimContext_Tuning(t *testing.T) {
	var in []types.Message
	for i := range 10 {
		in = append(in, toolMsg(fmt.Sprint(i), strings.Repeat(fmt.Sprint(i%5), 1500)))
	}
	run := func(change func(*types.OptimizationTuning)) (cleared, repeated int) {
		o := types.RequestOptimization{ClearOldResults: true, DedupResults: true, OptimizationTuning: types.DefaultOptimizationTuning()}
		change(&o.OptimizationTuning)
		out, _ := trim(in, o, 20000)
		for _, m := range out {
			switch s := contentOf(t, m); {
			case s == clearedText:
				cleared++
			case strings.HasPrefix(s, "[Same"):
				repeated++
			}
		}
		return
	}
	if c, n := run(func(*types.OptimizationTuning) {}); c != 0 || n != 0 {
		t.Errorf("by default: %d cleared, %d replaced, want none", c, n)
	}
	if c, _ := run(func(o *types.OptimizationTuning) { o.ClearAtPercent = 50 }); c == 0 || c > 5 {
		t.Errorf("clearing from 50%%: %d cleared", c)
	}
	if c, _ := run(func(o *types.OptimizationTuning) { o.ClearAtPercent, o.KeepResults = 50, 10 }); c != 0 {
		t.Errorf("keeping all ten: %d cleared", c)
	}
	if _, n := run(func(o *types.OptimizationTuning) { o.MinRepeatChars = 1000 }); n != 5 {
		t.Errorf("shorter repeats allowed: %d replaced, want 5", n)
	}
}
