package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/behaviour"
)

// In the pump there is no net/http to recover: this panic ends the process.
func TestPumpPanicOnHugeNumber(t *testing.T) {
	rules, err := behaviour.Compile(types.AliasBehaviour{Schema: json.RawMessage(`{"type":"number","minimum":0}`), Check: true})
	if err != nil {
		t.Fatal(err)
	}
	h, reg, _, _ := pumpHandler(time.Minute)
	subscribe(t, reg, context.Background(), "h")
	req := &types.InferenceRequest{ID: "r"}
	ch := make(chan *types.ChunkMsg, 4)
	ch <- &types.ChunkMsg{Delta: "1e1000001", Done: true, FinishReason: "stop"}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("pump goroutine panics, which would stop the router: %v", p)
		}
	}()
	h.pumpForFollowers(req, &tap{dedup: reg, hash: "h", check: &checker{h: h, req: req, rules: rules}}, ch, partialAnswer{})
}

// Exactly one terminal event, whatever happens and whenever.
func TestOneTerminalEvent(t *testing.T) {
	const n = 3000
	for seed := 0; seed < n; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		var cs []types.ChunkMsg
		for i := r.Intn(8); i > 0; i-- {
			switch r.Intn(6) {
			case 0:
				cs = append(cs, types.ChunkMsg{})
			case 1:
				cs = append(cs, types.ChunkMsg{Delta: "t"})
			case 2:
				cs = append(cs, types.ChunkMsg{ReasoningDelta: "r"})
			case 3, 4:
				cs = append(cs, types.ChunkMsg{ToolCallsDelta: json.RawMessage(fmt.Sprintf(`[{"index":%d,"id":"i","function":{"name":"f","arguments":"x"}}]`, r.Intn(3)))})
			case 5:
				if len(cs) == 0 {
					cs = append(cs, types.ChunkMsg{Requeued: true})
				}
			}
		}
		end := r.Intn(3)
		switch end {
		case 0:
			cs = append(cs, types.ChunkMsg{Done: true, FinishReason: "stop"})
		case 1:
			cs = append(cs, types.ChunkMsg{Done: true, Error: "e", ErrorStatus: 502})
		}
		ch := make(chan *types.ChunkMsg, len(cs))
		for _, c := range cs {
			ch <- &c
		}
		close(ch)
		f := []string{"openai", "anthropic", "openai-responses"}[r.Intn(3)]
		w := httptest.NewRecorder()
		(&Handler{}).streamResponse(w, httptest.NewRequest("POST", "/", nil), &types.InferenceRequest{SourceFmt: f}, ch, nil, nil)
		out := w.Body.String()
		if w.Code != http.StatusOK {
			if end != 1 {
				t.Fatalf("seed %d: %d", seed, w.Code)
			}
			continue
		}
		terms := map[string][]string{"openai": {"data: [DONE]\n\n"}, "anthropic": {"event: message_stop\n", "event: error\n"},
			"openai-responses": {"event: response.completed\n", "event: response.failed\n"}}[f]
		got, last := 0, 0
		for _, x := range terms {
			got += strings.Count(out, x)
			last = max(last, strings.LastIndex(out, x))
		}
		if got != 1 || strings.Contains(strings.TrimSuffix(out[last:], "\n\n"), "\n\n") {
			t.Fatalf("seed %d %s: %d terminal events\n%s", seed, f, got, out)
		}
	}
}
