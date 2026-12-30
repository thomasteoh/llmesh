package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	clientPkg "llmesh/client"
	"llmesh/client/internal/health"
	"llmesh/client/internal/stats"
	"llmesh/pkg/types"
)

type rvWorker struct {
	conn *Conn
	ws   *websocket.Conn
	got  chan map[string]any
}

func rvStart(t *testing.T, slots int, chat http.HandlerFunc) *rvWorker {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"total_slots":%d}`, slots) })
	mux.HandleFunc("/v1/chat/completions", chat)
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)
	rw := &rvWorker{got: make(chan map[string]any, 1000)}
	up := make(chan *websocket.Conn, 1)
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		up <- c
		for {
			var m map[string]any
			if c.ReadJSON(&m) != nil {
				return
			}
			rw.got <- m
		}
	}))
	t.Cleanup(router.Close)
	rw.conn = New(&clientPkg.Config{RouterURL: router.URL, RouterToken: "ct", Models: []clientPkg.ModelConfig{{Name: "m", Endpoint: backend.URL}}}, "t", stats.New())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rw.conn.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	rw.ws = <-up
	return rw
}

func (rw *rvWorker) next(t *testing.T, typ string, d time.Duration) map[string]any {
	end := time.After(d)
	for {
		select {
		case m := <-rw.got:
			if m["type"] == typ {
				return m
			}
		case <-end:
			return nil
		}
	}
}

func (rw *rvWorker) job(id, prompt string) {
	rw.ws.WriteJSON(types.JobMsg{Type: "job", Request: types.InferenceRequest{ID: id, Model: "m",
		Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"` + prompt + `"`)}}}})
}

// One caller's request that the backend always answers 500 (a chat template
// that rejects its messages, say) is sent up to MaxAttempts = 3 times, and
// that alone trips the breaker on a model that is fine for everyone else.
func TestOneBadRequestWithdrawsModel(t *testing.T) {
	rw := rvStart(t, 4, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "poison") {
			w.WriteHeader(500)
			io.WriteString(w, `{"error":{"code":500,"message":"Conversation roles must alternate user/assistant","type":"server_error"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"fine"},"finish_reason":"stop"}]}`)
	})
	rw.next(t, "register", 5*time.Second)
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < types.MaxAttempts; i++ {
		rw.job("same-request", "poison")
		if e := rw.next(t, "error", 2*time.Second); e == nil || e["final"] == true {
			t.Fatalf("attempt %d: %v", i+1, e)
		}
	}
	if reg := rw.next(t, "register", 500*time.Millisecond); reg != nil {
		ms, _ := reg["models"].([]any)
		t.Errorf("after one bad request the worker registered with %d models; local slots now %d of 4", len(ms), rw.conn.SlotPool().Capacity())
	}
	rw.job("other", "hello")
	if c := rw.next(t, "chunk", 2*time.Second); c == nil || c["delta"] != "fine" {
		t.Errorf("another request got %v", c)
	}
}

// llama-server dies with every slot busy and is back at once.
func TestCrashWithBusySlots(t *testing.T) {
	var in atomic.Int32
	crash := make(chan struct{})
	rw := rvStart(t, 8, func(w http.ResponseWriter, r *http.Request) {
		in.Add(1)
		<-crash
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	})
	rw.next(t, "register", 5*time.Second)
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < 8; i++ {
		rw.job(fmt.Sprint("j", i), "x")
	}
	for in.Load() < 8 {
		time.Sleep(5 * time.Millisecond)
	}
	close(crash)
	// The worker registers again as soon as the model is withdrawn, which can
	// be before the last of the errors.
	var reg map[string]any
	end := time.After(10 * time.Second)
	for errs := 0; errs < 8 || reg == nil; {
		select {
		case m := <-rw.got:
			switch m["type"] {
			case "error":
				errs++
			case "register":
				reg = m
			}
		case <-end:
			t.Fatalf("%d errors, registered %v", errs, reg)
		}
	}
	rw.conn.inner.Recheck()
	br := rw.conn.breaker()
	if d := time.Until(br.OpenUntil("m")); d <= 0 || d > health.FirstCooldown {
		t.Errorf("one crash, 8 jobs in flight: model withdrawn for %v", d.Round(time.Second))
	}
	if len(reg["models"].([]any)) != 0 {
		t.Errorf("registered %v", reg)
	}
	if n := rw.conn.SlotPool().Capacity(); n != 8 {
		t.Errorf("%d slots left for local requests, want 8", n)
	}
}
