package dedup

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"llmesh/pkg/types"
	"llmesh/router/internal/translate"
)

func rvWorkerView(r types.InferenceRequest, native bool) string {
	var formats []string
	if native {
		formats = []string{"anthropic"}
	}
	w := r.ForModel(formats).ForWorker()
	b, err := json.Marshal(w)
	if err != nil {
		return "unmarshalable: " + err.Error()
	}
	return string(b)
}

func rvReq(r *rand.Rand) types.InferenceRequest {
	pick := func(s ...string) string { return s[r.Intn(len(s))] }
	raw := func(s ...string) json.RawMessage {
		if p := pick(s...); p != "" {
			return json.RawMessage(p)
		}
		return nil
	}
	fl := func() *float64 {
		v := []float64{0, 0.5, 1}[r.Intn(3)]
		if r.Intn(3) == 0 {
			return nil
		}
		return &v
	}
	q := types.InferenceRequest{Model: pick("m", "m@a", "n"), MaxTokens: r.Intn(2), Temperature: fl(), TopP: fl(),
		Tools: raw("", "[]", `[{"type":"function"}]`), ToolChoice: raw("", `"auto"`, `"none"`)}
	for i := r.Intn(3); i > 0; i-- {
		q.Messages = append(q.Messages, types.Message{Role: pick("user", "tool"), Content: raw("", `"a"`, `"b"`, `[{"type":"text","text":"a"}]`),
			ToolCalls: raw("", `[{"id":"x"}]`), ToolCallID: pick("", "a", "b"), Name: pick("", "a"), ReasoningContent: pick("", "a")})
	}
	if r.Intn(2) == 0 {
		q.Stop = []string{pick("a", "b")}
	}
	if r.Intn(2) == 0 {
		q.Params = map[string]json.RawMessage{pick("seed", "top_k"): raw("1", "2")}
	}
	return q
}

// Equal keys mean equal worker-visible requests, over random pairs that differ in one or no field.
func TestKeyCoversWorkerFields(t *testing.T) {
	seen := map[string]string{}
	const n = 50000
	r := rand.New(rand.NewSource(1))
	for i := 0; i < n; i++ {
		q := rvReq(r)
		h, v := ContentHashScoped(&q, false, "s"), rvWorkerView(q, false)
		if old, ok := seen[h]; ok && old != v {
			t.Fatalf("same key:\n%s\n%s", old, v)
		}
		seen[h] = v
	}
	t.Logf("%d requests, %d distinct keys", n, len(seen))
}

func TestBetaHeaderNotInKey(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":9,"temperature":0,"messages":[{"role":"user","content":"x"}]}`)
	a, _ := translate.AnthropicInboundNative(body, nil)
	b, _ := translate.AnthropicInboundNative(body, []string{"context-1m-2025-08-07", "interleaved-thinking-2025-05-14"})
	if ContentHashScoped(a, false, "s") == ContentHashScoped(b, false, "s") && rvWorkerView(*a, true) != rvWorkerView(*b, true) {
		t.Errorf("one key for two different jobs:\n%s\n%s", rvWorkerView(*a, true), rvWorkerView(*b, true))
	}
}

func TestNormalizeBigInts(t *testing.T) {
	mk := func(n string) *types.InferenceRequest {
		q, err := translate.OpenAIInbound([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"properties":{"id":{"enum":[` + n + `]}}}}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	a, b := mk("9007199254740992"), mk("9007199254740993")
	if ContentHashOpts(a, true) == ContentHashOpts(b, true) {
		t.Errorf("same key with normalisation for %s and %s", a.Tools, b.Tools)
	}
}

func TestDeepNesting(t *testing.T) {
	for _, d := range []int{9990, 9995, 9996, 9997, 9998, 9999} {
		mk := func(x string) *types.InferenceRequest {
			q, err := translate.AnthropicInboundNative([]byte(`{"model":"m","max_tokens":9,"metadata":`+strings.Repeat("[", d)+`"`+x+`"`+strings.Repeat("]", d)+`,"messages":[{"role":"user","content":"`+x+`"}]}`), nil)
			if err != nil {
				return nil
			}
			return q
		}
		a, b := mk("one"), mk("two")
		if a == nil {
			t.Logf("depth %d refused", d+1)
			continue
		}
		_, err := json.Marshal(types.JobMsg{Request: *a})
		same := ContentHashOpts(a, false) == ContentHashOpts(b, false)
		msg := fmt.Sprintf("depth %d: accepted; different requests share a key=%v; job marshal err=%v", d+1, same, err)
		if same || err != nil {
			t.Error(msg)
		} else {
			t.Log(msg)
		}
	}
}
