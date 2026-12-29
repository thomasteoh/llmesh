// pkg/wsclient/conn.go
//
// Shared WebSocket connection lifecycle for llmesh-client and llmesh-shim.
// Both components connect to the router over WebSocket, register, dispatch jobs,
// and handle reconnection with exponential backoff. This package captures that
// shared logic; callers supply the model list and job dispatcher via interfaces.
package wsclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand"
	"net"
	"net/url"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"llmesh/pkg/types"
)

const (
	pingInterval   = 30 * time.Second
	pongWait       = 60 * time.Second
	initialBackoff = time.Second
	maxBackoff     = 60 * time.Second
	// pingWriteWait bounds a ping write. Short, because a ping that cannot go
	// out within it is better retried on the next tick than left queued.
	pingWriteWait = 10 * time.Second
)

// writeWait bounds a single data-frame write. Without it a stalled TCP send
// window holds gorilla's write mutex indefinitely, which blocks the pings
// that keep the router's side of this connection alive.
// A variable for tests.
var writeWait = 30 * time.Second

// closeWait bounds sending the close frame at shutdown, and then waiting for
// the router to answer it. A variable for tests.
var closeWait = 2 * time.Second

// reprobeInterval is how often a ModelWatcher's models are probed again, so a
// backend that comes up, goes down, or is withdrawn is reflected in what the
// router is told without waiting for the connection to drop. A variable for
// tests.
var reprobeInterval = 15 * time.Second

var errFrameTooLarge = errors.New("message too large to send")

// jitter returns d perturbed by ±20% to avoid a thundering herd of workers all
// reconnecting in lockstep after a router restart.
func jitter(d time.Duration) time.Duration {
	delta := (rand.Float64()*2 - 1) * 0.2 * float64(d)
	return d + time.Duration(delta)
}

// ConnStats abstracts the live counters updated during connection lifecycle.
// Satisfied by *client/internal/stats.Stats and *shim/internal/stats.Stats.
type ConnStats interface {
	SetConnected(bool)
	IncrReconnects()
	IncrActive()
	DecrActive()
	IncrDone()
	IncrError()
}

// ModelProvider returns the models this connection should advertise on registration,
// plus the total number of inference slots detected (e.g. from llama.cpp total_slots).
// For llmesh-client it probes llama.cpp; for llmesh-shim it reads from config (slots=0).
type ModelProvider interface {
	Models(ctx context.Context) ([]types.ModelInfo, int)
}

// ModelWatcher is implemented by a ModelProvider whose models can change while
// connected: a backend starting late, crashing, or being withdrawn after
// repeated failures. When WatchModels is true, Models is called again every
// reprobeInterval (or at once after Recheck), and the worker registers afresh
// whenever the result changes.
type ModelWatcher interface {
	WatchModels() bool
}

// JobDispatcher handles a single job received from the router.
//
// Try is called in the read loop before acquiring a concurrency slot.
// It should perform any quick checks (e.g. backend availability) and return
// true to proceed or false to reject the job. On false, Try should send a
// suitable error back to the router itself. Try must be fast and non-blocking.
//
// Dispatch is called only when Try returns true and a concurrency slot is
// acquired. It runs inference and returns a non-nil error only when inference
// itself failed (not on ctx cancellation).
type JobDispatcher interface {
	Try(job types.JobMsg, send func(any) error) bool
	Dispatch(ctx context.Context, job types.JobMsg, send func(any) error) error
}

type jobCancel struct{ cancel context.CancelFunc }

// Conn manages a WebSocket connection to the router with automatic reconnection.
// It is safe to call Run from a single goroutine.
type Conn struct {
	routerURL   string
	kind        string // reported at registration; see types.RegisterMsg.Kind
	routerToken string
	maxConc     int
	version     string
	st          ConnStats
	models      ModelProvider
	jobs        JobDispatcher
	log         *slog.Logger
	pool        *SlotPool

	mu        sync.Mutex
	ws        *websocket.Conn
	cancelsMu sync.Mutex
	// cancels holds the jobs in progress by request ID. The value is a pointer
	// so that a finishing job can tell its own entry from that of a retry the
	// router has since sent under the same ID.
	cancels map[string]*jobCancel

	// localBusy is set while the router on the current connection has
	// announced types.FeatureLocalBusy: it is told about local load, and a
	// job that local requests leave no slot for is handed back to it.
	localBusy atomic.Bool
	// localKick wakes the goroutine that reports local load to the router.
	localKick chan struct{}
	// recheckKick asks the model watcher to probe now.
	recheckKick chan struct{}

	// drainTimeout is how long shutdown waits for jobs in flight to finish
	// before handing the rest back; 0 hands them back at once. force ends
	// the wait early (a second signal).
	drainTimeout time.Duration
	force        <-chan struct{}
	// routerDrain is set while the router on the current connection has
	// announced types.FeatureDrain; without it shutdown does not wait,
	// since an older router would keep sending jobs meanwhile.
	routerDrain atomic.Bool
	// online is set while registered with the router.
	online atomic.Bool
	// draining is set once shutdown has begun waiting for jobs.
	draining atomic.Bool
}

// New creates a Conn. Call Run to start the connection loop.
func New(
	routerURL, routerToken string,
	maxConc int,
	version string,
	st ConnStats,
	models ModelProvider,
	jobs JobDispatcher,
	log *slog.Logger,
) *Conn {
	c := &Conn{
		routerURL:   DialURL(routerURL),
		routerToken: routerToken,
		maxConc:     maxConc,
		version:     version,
		st:          st,
		models:      models,
		jobs:        jobs,
		log:         log,
		pool:        newSlotPool(),
		cancels:     make(map[string]*jobCancel),
		localKick:   make(chan struct{}, 1),
		recheckKick: make(chan struct{}, 1),
	}
	c.pool.SetLocalHook(c.kickLocal)
	return c
}

// DialURL turns the router address a user may have written into the
// WebSocket URL to dial: http:// and https:// become ws:// and wss://, since
// the dialer accepts only those, and an address with no path gets the
// router's worker endpoint, /ws/client.
func DialURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/ws/client"
	}
	return u.String()
}

// SetDrain makes shutdown let jobs in flight finish, for up to timeout, before
// handing the rest back to the router; closing force ends the wait early.
// Call before Run. Only a router that supports draining is waited on.
func (c *Conn) SetDrain(timeout time.Duration, force <-chan struct{}) {
	c.drainTimeout = timeout
	c.force = force
}

// Recheck asks for the models to be probed again now rather than at the next
// interval, e.g. because one has just been withdrawn. It never blocks.
func (c *Conn) Recheck() {
	select {
	case c.recheckKick <- struct{}{}:
	default:
	}
}

// jobCount is how many jobs this worker holds, running or waiting for a slot.
func (c *Conn) jobCount() int {
	c.cancelsMu.Lock()
	defer c.cancelsMu.Unlock()
	return len(c.cancels)
}

// waitForJobs blocks until no jobs remain, timeout passes, force is closed,
// or ctx ends. It reports whether every job finished.
func (c *Conn) waitForJobs(ctx context.Context, timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for c.jobCount() > 0 {
		select {
		case <-tick.C:
		case <-deadline.C:
			return false
		case <-c.force:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// kickLocal asks for the router to be told the current local load. It never
// blocks: the reporting goroutine reads the load when it sends, so wakeups
// that arrive while one is pending can be dropped.
func (c *Conn) kickLocal() {
	select {
	case c.localKick <- struct{}{}:
	default:
	}
}

// Pool returns the shared slot pool used to limit concurrency across both
// router-dispatched jobs and local API requests. Pass this to the local API
// server so local requests compete for the same slots and take priority over
// queued router jobs.
func (c *Conn) Pool() *SlotPool { return c.pool }

// Run connects to the router and reconnects on disconnect. Blocks until ctx is cancelled.
func (c *Conn) Run(ctx context.Context) {
	if w, ok := c.models.(ModelWatcher); ok && w.WatchModels() {
		go c.probeWhileOffline(ctx, reprobeInterval)
	}
	backoff := initialBackoff
	first := true
	for {
		if ctx.Err() != nil {
			return
		}
		if !first {
			c.st.IncrReconnects()
		}
		first = false
		registered, err := c.connect(ctx)
		c.online.Store(false)
		c.st.SetConnected(false)
		if ctx.Err() != nil {
			return // graceful shutdown completed
		}
		// A session that got as far as registering was healthy; reset the
		// backoff so a long-lived connection that later drops reconnects
		// promptly instead of inheriting a backoff grown during an earlier
		// outage. Only a never-registered attempt (router down, bad token)
		// keeps escalating.
		if registered {
			backoff = initialBackoff
		}
		if err != nil {
			wait := jitter(backoff)
			c.log.Error("ws: connect error", "error", err, "backoff", wait.String())
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return
			}
			if backoff < maxBackoff {
				backoff *= 2
			}
			continue
		}
		c.log.Info("ws: disconnected — reconnecting")
	}
}

func (c *Conn) connect(outerCtx context.Context) (registered bool, err error) {
	header := map[string][]string{
		"Authorization": {"Bearer " + c.routerToken},
	}
	// DialContext (not Dial) so a hanging TLS handshake is aborted promptly on
	// shutdown instead of blocking for the dialer's handshake timeout.
	conn, _, err := websocket.DefaultDialer.DialContext(outerCtx, c.routerURL, header)
	if err != nil {
		return false, err
	}
	conn.SetReadLimit(types.MaxFrame)

	// connCtx is cancelled when this connection closes or graceful shutdown completes.
	// Intentionally not derived from outerCtx so we control when job goroutines are cancelled.
	connCtx, connCancel := context.WithCancel(context.Background())

	c.mu.Lock()
	c.ws = conn
	c.mu.Unlock()

	defer func() {
		connCancel()
		conn.Close()
		c.mu.Lock()
		c.ws = nil
		c.mu.Unlock()
	}()

	// send targets this specific connection. After a reconnect a lingering job
	// goroutine from the old connection would otherwise write stale frames onto
	// the new socket; the c.ws == conn check drops those writes.
	send := func(msg any) error {
		tooLarge := false
		data, err := types.Frame(msg)
		if err != nil {
			return err
		}
		if len(data) > types.MaxFrame {
			// The router would end the connection over it, and every job here
			// with it. Fail the one job.
			c.log.Error("ws: answer too large to send", "bytes", len(data))
			chunk, ok := msg.(types.ChunkMsg)
			if !ok {
				return errFrameTooLarge
			}
			data, _ = types.Frame(types.ErrorMsg{Type: "error", RequestID: chunk.RequestID, Final: true,
				Message: "the answer is too large to pass on"})
			tooLarge = true
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.ws != conn {
			return nil // connection replaced; drop stale write
		}
		// Bound the write. A blocked send window would otherwise park this call
		// forever holding both c.mu and gorilla's write mutex, silently starving
		// the keepalive ping and the router's pong replies.
		conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
			// No write works after one has failed, but reads still would: the
			// router would go on sending jobs whose answers can't go back.
			conn.Close()
			return err
		}
		if tooLarge {
			return errFrameTooLarge
		}
		return nil
	}

	// Nothing is known about this router's features until it acknowledges
	// the registration.
	c.localBusy.Store(false)
	c.routerDrain.Store(false)
	reportLocal := func() {
		if c.localBusy.Load() {
			_ = send(types.LocalBusyMsg{Type: "local_busy", Slots: c.pool.LocalBusy()})
		}
	}
	go func() {
		for {
			select {
			case <-c.localKick:
				reportLocal()
			case <-connCtx.Done():
				return
			}
		}
	}()

	// Keepalive: refresh read deadline on every pong.
	conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	// Ping goroutine. It writes to conn directly rather than taking c.mu to read
	// c.ws: gorilla permits a control write concurrent with a data write, so
	// sharing the send mutex would only let a stalled chunk write block the
	// pings. connCtx bounds this goroutine to the current connection, so conn is
	// never a stale one.
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(pingWriteWait))
				if err == nil {
					continue
				}
				// A ping that timed out competing for the write mutex, or against
				// a briefly stalled socket, says nothing about the connection's
				// health — retry on the next tick. Returning here stopped
				// keepalive for the rest of the connection's life; the read
				// deadline then expired one pongWait later and killed a working
				// connection, taking every in-flight generation on it down.
				var netErr net.Error
				if errors.As(err, &netErr) {
					c.log.Debug("ws: ping deferred", "error", err)
					continue
				}
				return
			case <-connCtx.Done():
				return
			}
		}
	}()

	// Graceful shutdown watcher: on SIGTERM, let jobs in flight finish (when
	// configured and the router supports it), then hand back whatever is left
	// before cancelling job contexts and closing the connection.
	go func() {
		select {
		case <-outerCtx.Done():
			if c.drainTimeout > 0 && c.routerDrain.Load() {
				// Stop new jobs first: the router marks this worker draining,
				// and any job already on its way is handed straight back.
				c.draining.Store(true)
				_ = send(types.DrainingMsg{Type: "draining"})
				if n := c.jobCount(); n > 0 {
					c.log.Info("ws: shutting down, letting jobs in flight finish (signal again to stop now)",
						"jobs", n, "timeout", c.drainTimeout.String())
					if c.waitForJobs(connCtx, c.drainTimeout) {
						c.log.Info("ws: jobs finished")
					}
				}
			}
			if n := c.jobCount(); n > 0 {
				c.log.Info("ws: shutting down, handing jobs in flight back to the router", "jobs", n)
			}
			c.cancelsMu.Lock()
			ids := make([]string, 0, len(c.cancels))
			for id := range c.cancels {
				ids = append(ids, id)
			}
			c.cancelsMu.Unlock()
			for _, id := range ids {
				_ = send(types.ReleaseMsg{
					Type:      "release",
					RequestID: id,
					Reason:    types.ReleaseShutdown,
				})
			}
			// Cancel job goroutines, then send WS close. The read loop exits
			// when the router answers it, or when the timer closes the
			// connection under it. WriteControl, because WriteMessage would
			// use the deadline the last send left behind: on a worker idle for
			// longer than that the close frame never went out, and shutdown
			// hung until the read deadline.
			connCancel()
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
				time.Now().Add(closeWait))
			time.AfterFunc(closeWait, func() { conn.Close() })
		case <-connCtx.Done():
		}
	}()

	// Probe models and resolve concurrency limit.
	// detected slots from llama.cpp total_slots; c.maxConc=0 means auto-detect.
	models, detectedSlots := c.models.Models(connCtx)
	maxConc := c.maxConc
	if maxConc <= 0 {
		maxConc = detectedSlots
	}
	if maxConc < 1 {
		maxConc = 1
	}
	c.pool.Init(maxConc)

	if err := send(types.RegisterMsg{
		Type:          "register",
		Models:        models,
		MaxConcurrent: maxConc,
		Version:       c.version,
		Kind:          c.kind,
	}); err != nil {
		return registered, err
	}
	registered = true
	c.online.Store(true)
	c.st.SetConnected(true)
	c.log.Info("ws: registered with router", "models", models, "max_concurrent", maxConc)

	if w, ok := c.models.(ModelWatcher); ok && w.WatchModels() {
		go c.watchModels(connCtx, models, maxConc, send, reprobeInterval)
	}

	// Re-arm the read deadline now that probing is behind us. It was armed
	// before Models(), which issues unbounded HTTP probes to the backend — a
	// llama.cpp still loading a large model, or busy prefilling a long prompt,
	// can hold those past pongWait, and the first read below would then fail
	// instantly against an already-expired deadline. That looked like a worker
	// that registers and drops in a tight reconnect loop.
	conn.SetReadDeadline(time.Now().Add(pongWait))

	// Read loop.
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if outerCtx.Err() != nil {
				return registered, nil // graceful shutdown — not a connection error
			}
			return registered, err
		}
		conn.SetReadDeadline(time.Now().Add(pongWait))

		// Decode once into the union of all router→client message types rather
		// than decoding the envelope and then re-decoding the full message (which
		// re-parses the entire InferenceRequest for every job).
		var in struct {
			Type      string                 `json:"type"`
			Request   types.InferenceRequest `json:"request"`
			RequestID string                 `json:"request_id"`
			Features  []string               `json:"features"`
		}
		if err := json.Unmarshal(data, &in); err != nil {
			continue
		}

		switch in.Type {
		case "registered":
			for _, f := range in.Features {
				switch f {
				case types.FeatureLocalBusy:
					c.localBusy.Store(true)
					c.kickLocal() // the router starts from zero local load
				case types.FeatureDrain:
					c.routerDrain.Store(true)
				}
			}

		case "job":
			job := types.JobMsg{Type: in.Type, Request: in.Request}
			// A job sent before the router saw that this worker is draining
			// goes straight back, to run elsewhere.
			if c.draining.Load() {
				_ = send(types.ReleaseMsg{Type: "release", RequestID: job.Request.ID, Reason: types.ReleaseShutdown})
				continue
			}
			// Pre-check before accepting the job.
			// Try must be fast and non-blocking; it sends its own error if needed.
			if !c.jobs.Try(job, send) {
				continue
			}
			// Register the cancel func before spawning so a "cancel" message can
			// abort the job even while it is still waiting for a slot.
			jobCtx, cancel := context.WithCancel(connCtx)
			entry := &jobCancel{cancel: cancel}
			c.cancelsMu.Lock()
			c.cancels[job.Request.ID] = entry
			c.cancelsMu.Unlock()
			// Acquire the slot inside the goroutine — never on the read loop.
			// Blocking here would stall pong processing (dropping the connection
			// after pongWait) and cancel handling. This matters because local API
			// requests consume slots the router does not know about, so a router
			// job can wait arbitrarily long for a slot.
			go func(j types.JobMsg) {
				defer func() {
					c.cancelsMu.Lock()
					if c.cancels[j.Request.ID] == entry {
						delete(c.cancels, j.Request.ID)
					}
					c.cancelsMu.Unlock()
					cancel()
				}()
				defer func() {
					if r := recover(); r != nil {
						c.log.Error("ws: job dispatch panicked", "request_id", j.Request.ID, "panic", r)
						_ = send(types.ErrorMsg{Type: "error", RequestID: j.Request.ID, Message: "internal worker error"})
						c.st.IncrError()
					}
				}()
				// acquireRouter returns false when jobCtx is cancelled (shutdown,
				// disconnect, or an explicit cancel), yielding to waiting local
				// requests. The router requeues the job on disconnect, so no
				// notification is needed on that path.
				ok, busy := c.pool.acquireRouterOrYield(jobCtx, c.localBusy.Load())
				if busy {
					// Local requests hold the slot. Report the load first, so
					// the router does not hand the job straight back, then
					// return it to run elsewhere.
					reportLocal()
					c.log.Info("ws: local requests busy, returning job to router", "request_id", j.Request.ID)
					_ = send(types.ReleaseMsg{Type: "release", RequestID: j.Request.ID, Reason: types.ReleaseBusy})
					return
				}
				if !ok {
					return
				}
				defer c.pool.Release()
				c.st.IncrActive()
				defer func() {
					c.st.DecrActive()
					c.st.IncrDone()
				}()
				if err := c.jobs.Dispatch(jobCtx, j, send); err != nil {
					c.st.IncrError()
				}
			}(job)

		case "cancel":
			c.cancelsMu.Lock()
			if job, ok := c.cancels[in.RequestID]; ok {
				c.log.Info("ws: cancelling job", "request_id", in.RequestID)
				job.cancel()
				delete(c.cancels, in.RequestID)
			}
			c.cancelsMu.Unlock()
		}
	}
}

// probeWhileOffline probes models at startup and then every interval while not
// registered with the router, so that local requests, which do not need the
// router, find the models' names and the real slot count during an outage.
func (c *Conn) probeWhileOffline(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if !c.online.Load() {
			models, slots := c.models.Models(ctx)
			if ctx.Err() != nil {
				return
			}
			// With nothing up there is no slot count to go by; keep what the
			// pool has. Once registered, connect sets the capacity.
			if len(models) > 0 && !c.online.Load() {
				if c.maxConc > 0 {
					slots = c.maxConc
				}
				c.pool.Init(slots)
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// watchModels probes models every reprobeInterval, or at once after Recheck,
// and registers again whenever the models or slot count change. Registering
// again on the same connection updates what the router knows without dropping
// jobs in flight.
func (c *Conn) watchModels(ctx context.Context, models []types.ModelInfo, maxConc int, send func(any) error, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-c.recheckKick:
		case <-ctx.Done():
			return
		}
		next, slots := c.models.Models(ctx)
		if ctx.Err() != nil {
			return
		}
		nextConc := c.maxConc
		if nextConc <= 0 {
			nextConc = slots
		}
		if len(next) == 0 {
			// No model is up to say how many slots there are. Local requests
			// still use the pool, so it keeps its size.
			nextConc = maxConc
		}
		if nextConc < 1 {
			nextConc = 1
		}
		if reflect.DeepEqual(next, models) && nextConc == maxConc {
			continue
		}
		c.pool.Init(nextConc)
		if err := send(types.RegisterMsg{
			Type:          "register",
			Models:        next,
			MaxConcurrent: nextConc,
			Version:       c.version,
			Kind:          c.kind,
		}); err != nil {
			return
		}
		c.log.Info("ws: models changed, registered again", "models", next, "max_concurrent", nextConc)
		models, maxConc = next, nextConc
	}
}

// SetKind sets the worker kind reported at registration ("llama.cpp",
// "shim"). Call before Run.
func (c *Conn) SetKind(kind string) { c.kind = kind }
