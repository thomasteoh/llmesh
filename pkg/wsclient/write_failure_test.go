package wsclient

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"llmesh/pkg/types"
)

// floodJobs streams big chunks until told, recording write errors.
type floodJobs struct {
	started, failed atomic.Int32
	firstErr        chan struct{}
}

func (*floodJobs) Try(types.JobMsg, func(any) error) bool { return true }
func (j *floodJobs) Dispatch(ctx context.Context, job types.JobMsg, send func(any) error) error {
	j.started.Add(1)
	big := strings.Repeat("x", 1<<20)
	for i := 0; i < 30 && ctx.Err() == nil; i++ {
		if send(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID, Delta: big}) != nil {
			if j.failed.Add(1) == 1 {
				close(j.firstErr)
			}
			big = "x"
		}
	}
	send(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID, Done: true})
	return nil
}

// A write that times out leaves gorilla refusing every later write. The
// connection can only receive after that, so it should be dropped at once.
func TestConnectionKeptAfterWriteFailure(t *testing.T) {
	old := writeWait
	writeWait = 300 * time.Millisecond
	defer func() { writeWait = old }()
	conns := make(chan *websocket.Conn, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c.ReadMessage() // register, then stop reading for a while
		c.NetConn().(*net.TCPConn).SetReadBuffer(4096)
		conns <- c
	}))
	defer srv.Close()
	jobs := &floodJobs{firstErr: make(chan struct{})}
	models := &switchModels{}
	models.set(types.ModelInfo{Name: "m"})
	c := New(srv.URL, "ct", 4, "t", nopStats{}, models, jobs, slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	conn := <-conns
	send := func(id string) error {
		b, _ := json.Marshal(types.JobMsg{Type: "job", Request: types.InferenceRequest{ID: id, Model: "m"}})
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	send("j1")
	<-jobs.firstErr
	// The router recovers and reads everything there is.
	var frames atomic.Int32
	closed := make(chan struct{})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				close(closed)
				return
			}
			frames.Add(1)
		}
	}()
	start := time.Now()
	for i := 0; i < 2; i++ {
		time.Sleep(500 * time.Millisecond)
		before := frames.Load()
		n := jobs.started.Load()
		send("later")
		time.Sleep(100 * time.Millisecond)
		if jobs.started.Load() > n {
			t.Logf("%v after the write failed: worker still online=%v, accepted and ran a job, router received %d frames for it",
				time.Since(start).Round(100*time.Millisecond), c.online.Load(), frames.Load()-before)
		}
	}
	select {
	case <-closed:
	default:
		t.Error("connection still open 1s after it became write-dead; only the 60s read deadline ends it, and each job received renews that")
	}
}
