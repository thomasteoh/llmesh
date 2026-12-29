package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	clientPkg "llmesh/client"
	"llmesh/client/internal/localapi"
	"llmesh/client/internal/stats"
	"llmesh/pkg/types"
)

// rvBackend misbehaves according to the first message's text: a number that
// seeds what it does.
func rvBackend() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			return
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"m"}]}`)
			return
		case "/props":
			io.WriteString(w, `{"total_slots":3,"n_ctx":4096}`)
			return
		}
		var req struct {
			Stream   bool
			Messages []struct{ Content string }
		}
		json.NewDecoder(r.Body).Decode(&req)
		seed, _ := strconv.ParseInt(req.Messages[0].Content, 10, 64)
		rng := rand.New(rand.NewSource(seed))
		kind := rng.Intn(10)
		nap := func() bool {
			select {
			case <-time.After(time.Duration(rng.Intn(4000)) * time.Microsecond):
				return true
			case <-r.Context().Done():
				return false
			}
		}
		if !nap() {
			return
		}
		switch kind {
		case 0:
			w.WriteHeader(500)
			io.WriteString(w, `{"error":{"message":"boom"}}`)
			return
		case 1:
			w.WriteHeader(400)
			return
		case 2:
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		if !req.Stream {
			io.WriteString(w, `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`)
			return
		}
		f := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		for i, n := 0, rng.Intn(25); i < n; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"t%d\"}}]}\r\n\r\n", i)
			f.Flush()
			if !nap() {
				return
			}
		}
		switch kind {
		case 3:
			io.WriteString(w, "data: {\"error\":{\"message\":\"mid\",\"code\":500}}\n\n")
			return
		case 4:
			return // truncated
		case 5:
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		if kind != 6 {
			io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
}

type rvJob struct {
	terminals []string
	cancelled bool
	conn      int
	late      int
}

type rvRouter struct {
	mu     sync.Mutex
	conn   *websocket.Conn
	gen    int
	lost   map[int]bool // connections the test dropped
	jobs   map[string]*rvJob
	regs   int
	drain  bool
	frames int
}

func (f *rvRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	f.mu.Lock()
	f.gen++
	gen := f.gen
	f.mu.Unlock()
	for {
		_, data, err := c.ReadMessage()
		if err != nil {
			f.mu.Lock()
			f.lost[gen] = true
			if f.conn == c {
				f.conn = nil
			}
			f.mu.Unlock()
			return
		}
		var m struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			Done      bool   `json:"done"`
			Reason    string `json:"reason"`
		}
		json.Unmarshal(data, &m)
		f.mu.Lock()
		f.frames++
		switch m.Type {
		case "register":
			f.regs++
			c.WriteJSON(types.RegisteredMsg{Type: "registered", Features: []string{types.FeatureDrain, types.FeatureLocalBusy}})
			f.conn = c
		case "draining":
			f.drain = true
		case "chunk", "error", "release":
			if j := f.jobs[m.RequestID]; j != nil {
				if len(j.terminals) > 0 {
					j.late++
				}
				if m.Type != "chunk" || m.Done {
					j.terminals = append(j.terminals, m.Type+":"+m.Reason)
				}
			}
		}
		f.mu.Unlock()
	}
}

func rvOnce(t *testing.T, seed int64, totals map[string]int) {
	rng := rand.New(rand.NewSource(seed))
	backend := rvBackend()
	fr := &rvRouter{lost: map[int]bool{}, jobs: map[string]*rvJob{}}
	router := httptest.NewServer(fr)
	st := stats.New()
	cfg := &clientPkg.Config{RouterURL: router.URL, RouterToken: "ct", Models: []clientPkg.ModelConfig{{Endpoint: backend.URL}}}
	c := New(cfg, "t", st)
	drain := time.Duration(rng.Intn(3)) * 40 * time.Millisecond
	c.SetDrain(drain, make(chan struct{}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()

	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	c.SlotPool().Init(1)
	ls := localapi.New(cfg, st, c.SlotPool())
	ls.SetDrain(time.Second, make(chan struct{}))
	lctx, lcancel := context.WithCancel(context.Background())
	ldone := make(chan struct{})
	go func() { ls.Run(lctx, addr); close(ldone) }()

	tr := &http.Transport{}
	hc := &http.Client{Transport: tr}
	var lwg sync.WaitGroup
	var live []string
	drops := 0
	for i := 0; i < 120; i++ {
		time.Sleep(time.Duration(rng.Intn(3000)) * time.Microsecond)
		fr.mu.Lock()
		for end := time.Now().Add(2 * time.Second); fr.conn == nil && time.Now().Before(end); { // reconnecting
			fr.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			fr.mu.Lock()
		}
		conn, gen := fr.conn, fr.gen
		r := rng.Intn(100)
		if r >= 82 && seed%2 == 1 {
			r = rng.Intn(82) // odd seeds: router traffic only
		}
		switch {
		case r < 60 && conn != nil:
			id := fmt.Sprintf("%d-%d", seed, i)
			fr.jobs[id] = &rvJob{conn: gen}
			live = append(live, id)
			conn.WriteJSON(types.JobMsg{Type: "job", Request: types.InferenceRequest{ID: id, Model: "m", Stream: rng.Intn(4) > 0,
				Messages: []types.Message{{Role: "user", Content: json.RawMessage(strconv.Quote(strconv.Itoa(rng.Int())))}}}})
			totals["jobs"]++
		case r < 80 && conn != nil && len(live) > 0:
			id := live[max(0, len(live)-1-rng.Intn(4))]
			fr.jobs[id].cancelled = true
			conn.WriteJSON(types.CancelMsg{Type: "cancel", RequestID: id})
			totals["cancels"]++
		case r < 82 && conn != nil && drops < 2:
			drops++
			conn.NetConn().Close()
			fr.conn = nil
			totals["drops"]++
		case r >= 82:
			totals["local"]++
			lwg.Add(1)
			body := fmt.Sprintf(`{"model":"m","stream":true,"messages":[{"role":"user","content":"%d"}]}`, rng.Int())
			to := time.Duration(1+rng.Intn(60)) * time.Millisecond
			go func() {
				defer lwg.Done()
				lc, stop := context.WithTimeout(context.Background(), to)
				defer stop()
				req, _ := http.NewRequestWithContext(lc, "POST", "http://"+addr+"/v1/chat/completions", bytes.NewReader([]byte(body)))
				req.Header.Set("Content-Type", "application/json")
				if resp, err := hc.Do(req); err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}()
		}
		fr.mu.Unlock()
	}
	quiesce := rng.Intn(2) == 0
	if quiesce {
		lwg.Wait()
		pending := func() bool {
			fr.mu.Lock()
			defer fr.mu.Unlock()
			for _, j := range fr.jobs {
				if !j.cancelled && !fr.lost[j.conn] && len(j.terminals) == 0 {
					return true
				}
			}
			return st.ActiveJobs.Load() != 0
		}
		for end := time.Now().Add(5 * time.Second); pending() && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond) // a second terminal would show now
		if n := st.ActiveJobs.Load(); n != 0 {
			t.Errorf("seed %d: %d active after quiescing", seed, n)
		}
		// Every slot can be had: none leaked.
		capa := c.SlotPool().Capacity()
		actx, stop := context.WithTimeout(context.Background(), time.Second)
		for i := 0; i < capa; i++ {
			if !c.SlotPool().AcquireLocal(actx) {
				t.Errorf("seed %d: slot %d of %d leaked", seed, i+1, capa)
			}
		}
		// And no more: none released twice.
		x, stop2 := context.WithTimeout(context.Background(), 5*time.Millisecond)
		if c.SlotPool().AcquireLocal(x) {
			t.Errorf("seed %d: more slots than capacity", seed)
			c.SlotPool().ReleaseLocal()
		}
		stop2()
		stop()
		for i := 0; i < capa; i++ {
			c.SlotPool().ReleaseLocal()
		}
		fr.mu.Lock()
		for id, j := range fr.jobs {
			if !j.cancelled && !fr.lost[j.conn] && len(j.terminals) != 1 {
				t.Errorf("seed %d: job %s has terminals %v", seed, id, j.terminals)
			}
		}
		fr.mu.Unlock()
		totals["quiesced"]++
	}
	fr.mu.Lock()
	for i := 0; i < 6 && !quiesce && fr.conn != nil; i++ {
		id := fmt.Sprintf("%d-last%d", seed, i)
		fr.jobs[id] = &rvJob{conn: fr.gen}
		fr.conn.WriteJSON(types.JobMsg{Type: "job", Request: types.InferenceRequest{ID: id, Model: "m", Stream: true,
			Messages: []types.Message{{Role: "user", Content: json.RawMessage(strconv.Quote(strconv.Itoa(rng.Int())))}}}})
		totals["jobs"]++
	}
	fr.mu.Unlock()
	time.Sleep(time.Duration(rng.Intn(20)) * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatalf("seed %d: Run did not return", seed)
	}
	lcancel()
	<-ldone
	lwg.Wait()
	time.Sleep(20 * time.Millisecond)
	fr.mu.Lock()
	for id, j := range fr.jobs {
		if len(j.terminals) > 1 {
			totals["dup "+strings.Join(j.terminals, "+")]++
			if !strings.Contains(strings.Join(j.terminals, "+"), "client_shutdown") {
				t.Errorf("seed %d: job %s terminals %v", seed, id, j.terminals)
			}
		}
		if len(j.terminals) == 1 {
			totals[j.terminals[0]]++
		}
		if j.late > 0 {
			totals["late frames"]++
		}
	}
	fr.mu.Unlock()
	for end := time.Now().Add(3 * time.Second); st.ActiveJobs.Load() != 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := st.ActiveJobs.Load(); n != 0 {
		t.Errorf("seed %d: %d active after shutdown", seed, n)
	}
	tr.CloseIdleConnections()
	router.Close()
	backend.Close()
}

func TestWorkerRandomEvents(t *testing.T) {
	log = slog.New(slog.NewTextHandler(io.Discard, nil))
	stdlog.SetOutput(io.Discard)
	runs := 10
	if s := os.Getenv("WORKER_RUNS"); s != "" {
		runs, _ = strconv.Atoi(s)
	}
	base := int64(1)
	if s := os.Getenv("WORKER_SEED"); s != "" {
		base, _ = strconv.ParseInt(s, 10, 64)
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	before := runtime.NumGoroutine()
	totals := map[string]int{}
	for i := 0; i < runs; i++ {
		rvOnce(t, base+int64(i), totals)
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+1 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("runs=%d goroutines before=%d after=%d totals=%v", runs, before, runtime.NumGoroutine(), totals)
	if n := runtime.NumGoroutine(); n > before+1 {
		buf := make([]byte, 1<<16)
		t.Errorf("goroutines leaked: %d -> %d\n%s", before, n, buf[:runtime.Stack(buf, true)])
	}
}
