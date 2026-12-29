package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

func rvStream(t *testing.T, spec Spec, h http.HandlerFunc) (out []Chunk, err error, took time.Duration) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	spec.Type, spec.URL = "http", srv.URL
	start := time.Now()
	err = RunStream(context.Background(), &spec, &types.InferenceRequest{Model: "m", Stream: true}, func(c Chunk) { out = append(out, c) })
	return out, err, time.Since(start)
}

const rvAnthropic = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// message_stop ends the answer, but the reader waits for the body to end.
func TestAnthropicErrorAfterDone(t *testing.T) {
	out, err, took := rvStream(t, Spec{Format: "anthropic", IdleTimeout: 500 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, rvAnthropic)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	if last := out[len(out)-1]; last.Done && err != nil {
		t.Errorf("held %v, then a second terminal message after done: %v", took, err)
	}
	out, err, _ = rvStream(t, Spec{Format: "anthropic"}, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, rvAnthropic)
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	})
	if last := out[len(out)-1]; last.Done && err != nil {
		t.Errorf("connection cut after message_stop: done and then error: %v", err)
	}
}

func TestOpenAIShapes(t *testing.T) {
	const end = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for name, s := range map[string]string{
		"role chunk with tool_calls null": "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":null}}]}\n\n" + end,
		"content as parts":                "data: {\"choices\":[{\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"answer\"}]}}]}\n\n" + end,
		"json error with 200":             `{"error":{"message":"bad","code":400}}`,
		"json answer, stream ignored":     `{"choices":[{"message":{"content":"answer"},"finish_reason":"stop"}]}`,
	} {
		out, err, _ := rvStream(t, Spec{Format: "openai"}, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, s) })
		if name == "json error with 200" {
			var ue *upstream.Error
			if !errors.As(err, &ue) || !ue.Final() {
				t.Errorf("%s: reason lost: %v", name, err)
			}
			continue
		}
		last := len(out) - 1
		if err != nil || last < 0 || !out[last].Done {
			t.Errorf("%s: %v %+v", name, err, out)
		} else if want := name[0] == 'c' || name[0] == 'j'; want != (out[0].Delta == "answer") || !want && last != 0 {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

// Connections opened to the upstream for sequential requests.
func TestConnectionReuse(t *testing.T) {
	for _, format := range []string{"openai", "anthropic"} {
		var conns atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if format == "anthropic" {
				io.WriteString(w, rvAnthropic)
				return
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond) // the final empty chunk trails, as over a network
		}))
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		srv.Start()
		for i := 0; i < 20; i++ {
			if err := RunStream(context.Background(), &Spec{Type: "http", Format: format, URL: srv.URL}, &types.InferenceRequest{Model: "m"}, func(Chunk) {}); err != nil {
				t.Fatal(err)
			}
		}
		if n := conns.Load(); n > 2 {
			t.Errorf("%s: 20 streams one after another opened %d connections", format, n)
		}
		srv.Close()
	}
}
