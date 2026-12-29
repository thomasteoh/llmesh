package llamacpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

func rvInfer(t *testing.T, stream bool, h http.HandlerFunc) ([]Chunk, error, time.Duration) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out []Chunk
	start := time.Now()
	err := New(srv.URL, nil).Infer(ctx, types.InferenceRequest{Model: "m", Stream: stream}, "", func(c Chunk) { out = append(out, c) })
	return out, err, time.Since(start)
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, s) }
}

// The answer is complete at [DONE]; a server or proxy that leaves the
// response open after it must not keep the slot.
func TestSlotHeldAfterDone(t *testing.T) {
	out, _, took := rvInfer(t, true, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	if took > time.Second {
		t.Errorf("Infer returned %v after start, only because the test's context ended; done chunk had been sent: %v", took, out[len(out)-1].Done)
	}
}

func TestNullToolCalls(t *testing.T) {
	for _, v := range []string{"null", "[]"} {
		out, err, _ := rvInfer(t, true, body("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\",\"tool_calls\":"+v+"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		for _, c := range out {
			if !c.Done {
				t.Errorf("tool_calls %s: role-only chunk passed on as output: tool_calls_delta=%s (err %v)", v, c.ToolCallsDelta, err)
			}
		}
	}
}

func TestErrorBodyWith200OnStream(t *testing.T) {
	_, err, _ := rvInfer(t, true, body(`{"error":{"message":"context too long","type":"invalid_request_error","code":400}}`))
	var ue *upstream.Error
	if !errors.As(err, &ue) || !ue.Final() {
		t.Errorf("reason lost, and the request will be retried and count against the model: %v", err)
	}
}

func TestBackendIgnoresStream(t *testing.T) {
	out, err, _ := rvInfer(t, true, body(`{"choices":[{"message":{"content":"the whole answer"},"finish_reason":"stop"}]}`))
	if err != nil || len(out) != 1 || out[0].Delta != "the whole answer" || !out[0].Done {
		t.Errorf("answer thrown away: %v %v", out, err)
	}
}

func TestUndecodableEventIsSilent(t *testing.T) {
	const end = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for name, s := range map[string]string{
		"content parts":       "data: {\"choices\":[{\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"answer\"}]}}]}\n\n",
		"usage of odd shape":  "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}],\"usage\":\"none\"}\n\n",
		"heartbeat, not JSON": "data: ping\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n",
	} {
		if out, err, _ := rvInfer(t, true, body(s+end)); err != nil || len(out) != 2 || out[0].Delta != "answer" {
			t.Errorf("%s: %+v %v", name, out, err)
		}
	}
	for name, s := range map[string]string{
		"multi-line":  "data: {\"choices\":[{\"delta\":\ndata: {\"content\":\"answer\"}}]}\n\n",
		"broken json": "data: {\"choices\":[{\"delta\":{\"content\":\"ans\n\n",
	} {
		out, err, _ := rvInfer(t, true, body(s+"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		if err == nil && len(out) == 1 && out[0].Done && out[0].Delta == "" {
			t.Errorf("%s: output dropped, reported as a successful empty answer", name)
		}
	}
}

// Shapes a stream may take on the wire.
func TestHoldingShapes(t *testing.T) {
	// CRLF, no space after the colon, comments, split UTF-8, a 5 MB line.
	big := make([]byte, 5<<20)
	for i := range big {
		big[i] = 'a'
	}
	js, _ := json.Marshal(string(big))
	out, err, _ := rvInfer(t, true, func(w http.ResponseWriter, r *http.Request) {
		s := ": ping\r\n\r\nevent: x\r\ndata:{\"choices\":[{\"delta\":{\"content\":\"héé€\"}}]}\r\n\r\n" +
			fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\r\n\r\n", js) +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\r\n\r\ndata: [DONE]\r\n\r\n"
		for i := 0; i < 80; i++ {
			io.WriteString(w, s[i:i+1])
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, s[80:])
	})
	if err != nil || len(out) != 3 || out[0].Delta != "héé€" || len(out[1].Delta) != len(big) {
		t.Errorf("err %v, %d chunks", err, len(out))
	}
}
