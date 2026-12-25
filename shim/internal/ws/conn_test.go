package ws

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"llmesh/pkg/types"
	shimPkg "llmesh/shim"
	"llmesh/shim/internal/stats"
)

// A stopping shim finishes the request it is on. It used to abandon it, to be
// paid for again on another worker, or failed if output had begun.
func TestShutdownFinishesJobsInFlight(t *testing.T) {
	asked, answer := make(chan struct{}), make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		select {
		case <-answer:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"finished"},"finish_reason":"stop"}],"usage":{"completion_tokens":6}}`)
	}))
	defer api.Close()

	got := make(chan map[string]any, 16)
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			var m map[string]any
			if c.ReadJSON(&m) != nil {
				return
			}
			if m["type"] == "register" {
				c.WriteJSON(types.RegisteredMsg{Type: "registered", Features: []string{types.FeatureDrain}})
				c.WriteJSON(types.JobMsg{Type: "job", Request: types.InferenceRequest{ID: "j1", Model: "m",
					Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}}})
			}
			got <- m
		}
	}))
	defer router.Close()

	st := stats.New()
	conn := New(&shimPkg.Config{RouterURL: strings.Replace(router.URL, "http", "ws", 1), RouterToken: "ct-x", MaxConcurrent: 1,
		Models: []shimPkg.ModelConfig{{Name: "m", Backend: shimPkg.BackendConfig{Type: "http", Format: "openai", URL: api.URL}}}}, "test", st)
	conn.SetDrain(10*time.Second, make(chan struct{}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { conn.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	<-asked
	cancel()
	answered := false
	for {
		select {
		case m := <-got:
			switch m["type"] {
			case "draining":
				if !answered {
					answered = true
					close(answer)
				}
			case "release", "error":
				t.Fatalf("the job was given up: %v", m)
			case "chunk":
				if m["delta"] != "finished" {
					t.Fatalf("got %v", m)
				}
				if n := st.TotalTokens.Load(); n != 6 {
					t.Errorf("counted %d tokens, want 6", n)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no answer")
		}
	}
}
