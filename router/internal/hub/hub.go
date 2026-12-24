package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"llmesh/pkg/types"
	"llmesh/router/internal/latency"
)

// LeaseDuration is the maximum time a dispatched job may remain in-flight
// before the lease reaper reclaims the slot. Should be >= TTFT + activity timeouts.
// Configurable via config.yaml (timeouts.lease_minutes); default 20 min.
var LeaseDuration = 20 * time.Minute

// MaxAttempts aliases types.MaxAttempts for backward compatibility within this package.
const MaxAttempts = types.MaxAttempts

// maxReadBytes caps incoming WebSocket frame size to prevent a malicious client
// from sending a single oversized message that OOMs the router process.
const maxReadBytes = 16 << 20 // 16 MiB

const (
	// writeWait bounds a single frame written to a client. A job frame carrying
	// a 100k-token prompt is hundreds of kilobytes, and without a deadline a
	// stalled send window holds gorilla's write mutex forever — which also
	// blocks the pong replies the client needs to keep the link up, so one
	// congested dispatch could silently kill every job on that connection.
	writeWait = 30 * time.Second
	// pongWait is how long a client may go without any frame reaching us before
	// the connection is treated as dead. Generous relative to the client's
	// 30-second ping interval: a pong lost to write contention should cost a
	// retry, not the connection and every generation running on it.
	pongWait = 150 * time.Second
)

// isValidOrigin validates the Origin header against the Host header.
// It allows empty origin (non-browser clients) and host-based matching
// (scheme+host from Origin must match Host).
func isValidOrigin(origin, host string) bool {
	if origin == "" {
		return true // non-browser clients (curl, SDK) may not send Origin
	}
	u, err := parseOrigin(origin)
	if err != nil {
		return false // malformed origin
	}
	return u.Host == host
}

// parseOrigin extracts scheme and host from an origin string.
func parseOrigin(origin string) (schemeHost, error) {
	const sep = "://"
	idx := indexStr(origin, sep)
	if idx < 0 {
		return schemeHost{}, errMalformedOrigin
	}
	scheme := origin[:idx]
	rest := origin[idx+len(sep):]
	if scheme == "" || rest == "" {
		return schemeHost{}, errMalformedOrigin
	}
	return schemeHost{Scheme: scheme, Host: rest}, nil
}

type schemeHost struct {
	Scheme string
	Host   string
}

var errMalformedOrigin = fmt.Errorf("malformed origin")

func indexStr(s, substr string) int {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// Client represents a connected llmesh-client node.
type Client struct {
	ID                     string
	conn                   *websocket.Conn
	send                   chan []byte
	Models                 map[string]bool     // nil until "register" message received
	ModelContextSizes      map[string]int      // model name → n_ctx in tokens (0 = unknown)
	ModelContextTrainSizes map[string]int      // model name → n_ctx_train in tokens (0 = unknown)
	ModelModalities        map[string][]string // model name → advertised input modalities; absent = unknown
	ModelNative            map[string][]string // model name → API formats it takes verbatim; absent = none
	MaxConcurrent          int                 // 0 until "register" message received
	inFlight               atomic.Int32
	// localBusy is how many slots the worker reports its local API using or
	// waiting for (LocalBusyMsg). The router cannot see that load otherwise.
	localBusy atomic.Int32
	// draining is set once the worker says it is shutting down; it gets no
	// more jobs.
	draining   atomic.Bool
	Name       string
	Owner      string
	Token      string         // token hash (SHA-256 hex) — the hub never holds plaintext tokens
	Version    string         // client version from register message
	Kind       string         // "llama.cpp", "shim", or "" from older workers
	OwnerSlots map[string]int // model → slots reserved for owner; 0/unset = fully shared
	wg         sync.WaitGroup // tracks writeLoop + readLoop goroutines
	closeOnce  sync.Once      // ensures conn.Close() happens exactly once
	sendMu     sync.Mutex     // guards send channel close/send to prevent data race
	sendClosed bool
}

// ClientSummary is an alias for types.ClientSummary for backward compatibility.
// Defined in pkg/types to allow the scheduler to reference it without importing hub.
type ClientSummary = types.ClientSummary

func (c *Client) InFlight() int {
	return int(c.inFlight.Load())
}

// Busy is the slots taken: the router's jobs plus the worker's local load.
func (c *Client) Busy() int {
	return int(c.inFlight.Load() + c.localBusy.Load())
}

// hasRoom reports whether the client may take another job.
func (c *Client) hasRoom() bool {
	return !c.draining.Load() && c.Busy() < c.MaxConcurrent
}

func (c *Client) IncrInFlight() {
	c.inFlight.Add(1)
}

func (c *Client) DecrInFlight() {
	c.inFlight.Add(-1)
}

// close safely closes the WebSocket connection exactly once.
func (c *Client) close() {
	c.closeOnce.Do(func() { c.conn.Close() })
}

// closeSend closes the send channel exactly once, guarded by sendMu.
func (c *Client) closeSend() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if !c.sendClosed {
		c.sendClosed = true
		close(c.send)
	}
}

// jobLiveStats holds per-job counters updated atomically under read lock,
// avoiding write-lock contention on the hub mutex for every streamed chunk.
type jobLiveStats struct {
	firstChunkAt atomic.Pointer[time.Time]
	deltaCount   atomic.Int64
	// lastActivity is the UnixNano of the most recent chunk from the worker,
	// keep-alives included. Atomic rather than a field on the record because
	// the record is stored by value and rewriting it would need the hub write
	// lock once per token. See InFlightRecord.LeaseDeadline.
	lastActivity atomic.Int64
	// producedOutput records that the worker has emitted something the caller
	// can see — a text delta, a tool-call delta, or a terminal chunk. Distinct
	// from firstChunkAt, which counts text only and carries retry semantics
	// the lease must not disturb.
	producedOutput atomic.Bool
}

// InFlightRecord is a snapshot of a job currently being processed by a client.
type InFlightRecord struct {
	ClientID     string
	ClientToken  string
	ClientOwner  string // owner of the client that holds this job
	ClientName   string // name of the client connection that holds this job
	Req          types.InferenceRequest
	DispatchedAt time.Time // when the job was dispatched to this client
	LeaseExpiry  time.Time // DispatchedAt + LeaseDuration; the floor for LeaseDeadline
	live         *jobLiveStats
}

// LeaseDeadline returns the instant after which the reaper may reclaim this
// job's slot.
//
// The lease exists to reclaim slots held by workers that have died silently, so
// once a worker is demonstrably producing an answer the deadline has to measure
// silence rather than elapsed time. A fixed deadline from dispatch doubles as a
// cap on how long any single request may run: on slow local hardware a
// large-context generation that is streaming happily can pass 20 minutes, and
// reclaiming there cancels a healthy job mid-answer. The caller sees that as a
// stream that stops without a finish_reason, and then — once the cancelled
// worker's keep-alives stop too — as "worker stopped responding" one activity
// timeout later.
//
// Before a stream's first output the fixed deadline still applies. A worker sends
// keep-alive chunks throughout prompt evaluation, so extending the lease on
// those alone would let a job that never generates anything hold its slot
// forever.
func (r InFlightRecord) LeaseDeadline() time.Time {
	// A non-streaming job has no output to show until it is finished, so a
	// keep-alive is all it can offer; the handler waiting on it caps how long
	// the whole attempt may take.
	if r.live == nil || (r.Req.Stream && !r.live.producedOutput.Load()) {
		return r.LeaseExpiry
	}
	last := r.live.lastActivity.Load()
	if last == 0 {
		return r.LeaseExpiry
	}
	if d := time.Unix(0, last).Add(LeaseDuration); d.After(r.LeaseExpiry) {
		return d
	}
	return r.LeaseExpiry
}

// ClientLabel returns the "owner/name" identity of the client holding this job,
// matching how clients are labelled elsewhere in the portal. Returns "" when
// either part is unknown, so callers can treat it as unattributed.
func (r InFlightRecord) ClientLabel() string {
	if r.ClientOwner == "" || r.ClientName == "" {
		return ""
	}
	return r.ClientOwner + "/" + r.ClientName
}

// FirstChunkAt returns when the first non-empty delta arrived, or nil if not yet.
// Counts the single chunk of a batch response too, which is what the retry paths
// need: once any output exists the request cannot be safely re-dispatched, because
// a second attempt's body would be appended to the first's. For measuring latency
// use FirstTokenAt instead.
// ProducedOutput reports whether the caller has been sent any output for this
// attempt: text, reasoning, or tool calls. Retrying after that would repeat it
// to the caller, so it decides retries. FirstChunkAt counts text alone and
// would let a reasoning model's thinking be streamed twice.
func (r InFlightRecord) ProducedOutput() bool {
	return r.live != nil && r.live.producedOutput.Load()
}

func (r InFlightRecord) FirstChunkAt() *time.Time {
	if r.live == nil {
		return nil
	}
	return r.live.firstChunkAt.Load()
}

// FirstTokenAt returns when the first token arrived for a request whose first
// token is a distinct event from its completion, and nil otherwise. It is the
// only source anything measuring TTFT should ask.
//
// Both worker types answer a non-streaming request with exactly one chunk
// carrying the whole body, so a batch response's first delta timestamp is really
// its completion time. Reporting it as TTFT would state the entire inference
// duration as the model's time to start responding, inflating it by the whole
// decode phase. Streaming requests are the only ones that observe the two
// moments separately, so they are the only ones with a TTFT to report.
func (r InFlightRecord) FirstTokenAt() *time.Time {
	if !r.Req.Stream {
		return nil
	}
	return r.FirstChunkAt()
}

// DeltaCount returns the number of non-empty deltas received (≈ tokens generated).
func (r InFlightRecord) DeltaCount() int64 {
	if r.live == nil {
		return 0
	}
	return r.live.deltaCount.Load()
}

// Hub manages WebSocket client connections and acts as the client registry.
type Hub struct {
	mu           sync.RWMutex
	clients      map[string]*Client
	lastSeen     map[string]time.Time           // token → last disconnect time
	jobs         map[string]InFlightRecord      // requestID → in-flight record
	jobsByClient map[string]map[string]struct{} // clientID → set of requestIDs
	log          *slog.Logger

	// OnChunk is called when a client sends a ChunkMsg.
	OnChunk func(msg types.ChunkMsg)
	// OnError is called when a client sends an ErrorMsg.
	OnError func(msg types.ErrorMsg)
	// OnAvailable is called when a client becomes available (registered or finished a job).
	OnAvailable func()
	// OnRelease is called when a client releases a job back to the queue.
	// The caller should push the request back to the queue and wake the scheduler.
	OnRelease func(req types.InferenceRequest)

	// Latency records per-model queue wait, TTFT, and job duration observations.
	// Optional; nil disables latency tracking.
	Latency *latency.Recorder

	// Perf persists per-request inference performance for the portal's charts.
	// Optional; nil disables performance tracking.
	Perf PerfRecorder
}

// PerfRecorder persists one completed request's inference performance.
// Satisfied by *admin.PerfRecorder (duck typing — no import needed).
type PerfRecorder interface {
	RecordPerf(PerfSample)
}

// PerfSample is one completed request's timing and throughput measurements.
// Mirrors admin.PerfSample; declared here so the hub needs no admin import.
// Durations are milliseconds, and 0 means "not measured for this request".
type PerfSample struct {
	Owner    string
	KeyLabel string
	Model    string
	Client   string

	QueueMS float64 // enqueue → dispatch
	TotalMS float64 // enqueue → done (end-to-end)
	TTFTMS  float64 // dispatch → first token; 0 for non-streaming

	PrefillMS     float64
	PrefillTokens int
	DecodeMS      float64
	DecodeTokens  int

	FromBackend bool
}

// New creates and returns a new Hub.
func New(logger *slog.Logger) *Hub {
	return &Hub{
		clients:      make(map[string]*Client),
		lastSeen:     make(map[string]time.Time),
		jobs:         make(map[string]InFlightRecord),
		jobsByClient: make(map[string]map[string]struct{}),
		log:          logger,
	}
}

// ServeWS upgrades an HTTP connection to WebSocket and registers the client.
// The caller should have already validated auth.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request, name, owner, token string, ownerSlots map[string]int) {
	origin := r.Header.Get("Origin")
	if !isValidOrigin(origin, r.Host) {
		h.log.Warn("hub: ws origin rejected", "origin", origin, "host", r.Host)
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		h.log.Error("hub: ws upgrade error", "error", err)
		return
	}
	conn.SetReadLimit(maxReadBytes)

	client := &Client{
		ID:         uuid.New().String(),
		conn:       conn,
		send:       make(chan []byte, 64),
		Name:       name,
		Owner:      owner,
		Token:      token,
		OwnerSlots: ownerSlots,
	}

	h.mu.Lock()
	h.clients[client.ID] = client
	h.mu.Unlock()

	h.log.Info("hub: client connected", "id", client.ID, "name", name, "owner", owner)

	client.wg.Add(2)
	go h.writeLoop(client)
	h.readLoop(client)

	client.closeSend()
	client.wg.Wait()

	// Remove the client from the registry *before* snapshotting its in-flight
	// jobs. A job dispatched concurrently by the scheduler is tracked via
	// TrackJob, which now refuses to track for a client that is no longer
	// registered (returning false so the scheduler requeues it). Removing the
	// client first therefore guarantees every still-tracked job is captured
	// here and no new job can be tracked against this dead connection.
	h.mu.Lock()
	delete(h.clients, client.ID)
	if token != "" {
		h.lastSeen[token] = time.Now()
	}
	h.mu.Unlock()

	orphaned := h.InFlightJobsByClientID(client.ID)
	h.log.Info("hub: client disconnected", "id", client.ID)

	// Immediately fail (or retry) any jobs that were in-flight when the client disconnected.
	// Without this the caller would wait for the router's activity timer (2 min).
	for _, orphan := range orphaned {
		rec, ok := h.untrackJob(orphan.Req.ID, client.ID)
		if !ok {
			continue // lease reaper or a stale message already handled this job
		}
		client.DecrInFlight()
		req := retryRequest(rec.Req)
		// Only retry when no output was delivered; retrying a partially-streamed
		// request would concatenate the retry onto the partial response.
		if req.Attempts < MaxAttempts && !rec.ProducedOutput() && h.OnRelease != nil {
			h.log.Warn("hub: client disconnected during inference, retrying",
				"request_id", req.ID, "client_id", client.ID,
				"attempt", req.Attempts, "max_attempts", MaxAttempts)
			h.OnRelease(req)
		} else {
			h.log.Warn("hub: failing orphaned job on disconnect",
				"request_id", req.ID, "client_id", client.ID,
				"attempt", req.Attempts, "max_attempts", MaxAttempts,
				"partial", rec.ProducedOutput())
			if h.OnError != nil {
				h.OnError(types.ErrorMsg{
					Type:      "error",
					RequestID: req.ID,
					Message:   "client disconnected during inference",
				})
			}
		}
	}

	// Drop the (now-empty) per-client job index so it does not accumulate one
	// stale entry per reconnecting worker over the process lifetime.
	h.mu.Lock()
	delete(h.jobsByClient, client.ID)
	h.mu.Unlock()

	// OnAvailable signals that this client's slots are free; the scheduler
	// will also be woken by any OnRelease calls above (via sched.Wake), but
	// this covers the case where all orphaned jobs were already expired.
	if h.OnAvailable != nil {
		h.OnAvailable()
	}
}

func (h *Hub) readLoop(client *Client) {
	defer client.wg.Done()
	defer client.close()
	// Without a read deadline the router cannot tell a working connection from
	// one silently blackholed by a NAT or firewall timeout, and it holds that
	// client's jobs until their leases expire. Clients ping every 30s and send
	// keep-alive chunks while working, and both refresh this.
	client.conn.SetReadDeadline(time.Now().Add(pongWait))
	client.conn.SetPongHandler(func(string) error {
		client.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})
	client.conn.SetPingHandler(func(appData string) error {
		client.conn.SetReadDeadline(time.Now().Add(pongWait))
		// Reply on the write loop's behalf. Gorilla's default handler would do
		// this too, but with a 1-second deadline that a large job frame in
		// flight can easily exhaust, dropping the pong without a trace.
		err := client.conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(writeWait))
		if err == nil || errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		var netErr net.Error
		if errors.As(err, &netErr) {
			return nil // transient write contention; the next ping will retry
		}
		return err
	})
	for {
		_, data, err := client.conn.ReadMessage()
		if err != nil {
			return
		}
		client.conn.SetReadDeadline(time.Now().Add(pongWait))
		h.dispatch(client, data)
	}
}

func (h *Hub) writeLoop(client *Client) {
	defer client.wg.Done()
	for msg := range client.send {
		client.conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := client.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
			h.log.Error("hub: write error", "id", client.ID, "error", err)
			client.close() // force readLoop to exit immediately
			return
		}
	}
}

// inboundMsg is the union of every message type a client may send. Decoding
// once into this struct avoids a second json.Unmarshal of the full message on
// the per-token chunk hot path (previously: an envelope decode followed by a
// type-specific decode).
type inboundMsg struct {
	Type string `json:"type"`
	// register
	Models        []types.ModelInfo `json:"models"`
	MaxConcurrent int               `json:"max_concurrent"`
	Version       string            `json:"version"`
	Kind          string            `json:"kind"`
	// chunk
	RequestID      string           `json:"request_id"`
	Delta          string           `json:"delta"`
	ReasoningDelta string           `json:"reasoning_delta"`
	ToolCallsDelta json.RawMessage  `json:"tool_calls_delta"`
	Done           bool             `json:"done"`
	FinishReason   string           `json:"finish_reason"`
	Usage          *types.UsageInfo `json:"usage"`
	Native         string           `json:"native"`
	NativeBody     json.RawMessage  `json:"native_body"`
	// error
	Message string `json:"message"`
	Final   bool   `json:"final"`
	// release
	Reason string `json:"reason"`
	// local_busy
	Slots int `json:"slots"`
}

func (h *Hub) dispatch(client *Client, data []byte) {
	var in inboundMsg
	if err := json.Unmarshal(data, &in); err != nil {
		h.log.Warn("hub: bad message", "id", client.ID, "error", err)
		return
	}

	switch in.Type {
	case "register":
		msg := types.RegisterMsg{
			Type:          in.Type,
			Models:        in.Models,
			MaxConcurrent: in.MaxConcurrent,
			Version:       in.Version,
		}
		h.mu.Lock()
		client.Models = make(map[string]bool)
		client.ModelContextSizes = make(map[string]int)
		client.ModelContextTrainSizes = make(map[string]int)
		client.ModelModalities = make(map[string][]string)
		client.ModelNative = make(map[string][]string)
		for _, m := range msg.Models {
			client.Models[m.Name] = true
			if m.ContextSize > 0 {
				client.ModelContextSizes[m.Name] = m.ContextSize
			}
			if m.ContextTrain > 0 {
				client.ModelContextTrainSizes[m.Name] = m.ContextTrain
			}
			if len(m.Modalities) > 0 {
				client.ModelModalities[m.Name] = m.Modalities
			}
			if len(m.Native) > 0 {
				client.ModelNative[m.Name] = m.Native
			}
		}
		client.MaxConcurrent = msg.MaxConcurrent
		client.Version = msg.Version
		client.Kind = in.Kind
		h.mu.Unlock()
		h.log.Info("hub: client registered", "id", client.ID, "models", msg.Models, "max_concurrent", msg.MaxConcurrent, "version", msg.Version)
		h.SendToClient(client.ID, types.RegisteredMsg{Type: "registered", Features: []string{types.FeatureLocalBusy, types.FeatureDrain}})
		if h.OnAvailable != nil {
			h.OnAvailable()
		}

	case "draining":
		client.draining.Store(true)
		h.log.Info("hub: client draining, no new jobs", "id", client.ID, "in_flight", client.InFlight())

	case "local_busy":
		n := in.Slots
		if n < 0 {
			n = 0
		}
		h.mu.RLock()
		if max := client.MaxConcurrent; max > 0 && n > max {
			n = max
		}
		h.mu.RUnlock()
		if prev := client.localBusy.Swap(int32(n)); int32(n) < prev && h.OnAvailable != nil {
			h.OnAvailable()
		}

	case "chunk":
		msg := types.ChunkMsg{
			Type:           in.Type,
			RequestID:      in.RequestID,
			Delta:          in.Delta,
			ReasoningDelta: in.ReasoningDelta,
			ToolCallsDelta: in.ToolCallsDelta,
			Done:           in.Done,
			FinishReason:   in.FinishReason,
			Usage:          in.Usage,
		}
		h.mu.RLock()
		rec, ok := h.jobs[msg.RequestID]
		h.mu.RUnlock()
		// Output counts only from the client holding the job. A request keeps
		// its ID across attempts, so a superseded worker's late chunks would
		// otherwise land in the new attempt's answer, and any connected worker
		// that learned an ID could answer someone else's request.
		if !ok || rec.ClientID != client.ID {
			h.log.Debug("hub: dropping chunk for a job this client does not hold",
				"request_id", msg.RequestID, "client_id", client.ID)
			return
		}
		// Stamp the concrete model the scheduler resolved this job to. Nothing
		// else on the response path carries that name back to the HTTP handler,
		// which still holds the alias the caller sent.
		msg.Model = rec.Req.Model
		// Upstream events go to the caller unexamined, so they are taken
		// only from a worker that was sent the caller's own body: one
		// that got the converted request has no business producing them.
		if in.Native != "" || len(in.NativeBody) > 0 {
			h.mu.RLock()
			native := rec.Req.TakesNative(client.ModelNative[rec.Req.Model])
			h.mu.RUnlock()
			if native {
				msg.Native, msg.NativeBody = in.Native, in.NativeBody
			}
		}
		// Any chunk from the holding client proves the worker is alive, so
		// it renews the lease — keep-alives included, since those are how a
		// worker reports progress it has no output token for yet.
		if rec.live != nil {
			rec.live.lastActivity.Store(time.Now().UnixNano())
			if msg.Delta != "" || msg.ReasoningDelta != "" || len(msg.ToolCallsDelta) > 0 || msg.Native != "" || msg.Done {
				rec.live.producedOutput.Store(true)
			}
		}
		if msg.Delta != "" {
			if rec.live != nil {
				rec.live.deltaCount.Add(1)
				if rec.live.firstChunkAt.Load() == nil {
					now := time.Now()
					if rec.live.firstChunkAt.CompareAndSwap(nil, &now) {
						// First non-empty token. The swap above just published it, so
						// FirstTokenAt decides whether it is a measurable one — the
						// hourly perf buckets ask the same way, and a histogram that
						// disagreed with them would report a different TTFT for the
						// same request.
						if first := rec.FirstTokenAt(); first != nil && h.Latency != nil {
							h.Latency.RecordTTFT(rec.Req.Model, first.Sub(rec.DispatchedAt))
						}
					}
				}
			}
		}
		if msg.Done {
			if rec, ok := h.untrackJob(msg.RequestID, client.ID); ok {
				h.recordPerf(rec, msg.Usage, time.Now())
				client.DecrInFlight()
				if h.OnAvailable != nil {
					h.OnAvailable()
				}
			}
		}
		if h.OnChunk != nil {
			h.OnChunk(msg)
		}

	case "error":
		msg := types.ErrorMsg{
			Type:      in.Type,
			RequestID: in.RequestID,
			Message:   in.Message,
			Final:     in.Final,
		}
		rec, ok := h.untrackJob(msg.RequestID, client.ID)
		if !ok {
			// Stale error for a job this client no longer holds (already
			// completed, expired, cancelled, or re-dispatched elsewhere).
			// Dropping it avoids failing a request that is now running on
			// another client.
			return
		}
		client.DecrInFlight()
		if h.OnAvailable != nil {
			h.OnAvailable()
		}
		req := retryRequest(rec.Req)
		// Only retry if no output has been delivered yet. Retrying after the
		// caller has already received partial tokens would concatenate the new
		// attempt's full response onto the partial one.
		if !msg.Final && req.Attempts < MaxAttempts && !rec.ProducedOutput() && h.OnRelease != nil {
			h.log.Warn("hub: client inference error, retrying",
				"request_id", req.ID, "client_id", client.ID,
				"message", msg.Message,
				"attempt", req.Attempts, "max_attempts", MaxAttempts)
			h.OnRelease(req)
			return
		}
		if rec.ProducedOutput() {
			h.log.Warn("hub: inference error after partial output, failing without retry",
				"request_id", req.ID, "client_id", client.ID, "message", msg.Message)
		}
		if h.OnError != nil {
			h.OnError(msg)
		}

	case "release":
		// Mark a stopping worker before requeueing what it hands back, or the
		// scheduler can pick the same worker for the job again.
		if in.Reason == types.ReleaseShutdown {
			client.draining.Store(true)
		}
		rec, ok := h.untrackJob(in.RequestID, client.ID)
		if !ok {
			return // already completed, expired, reassigned, or unknown
		}
		client.DecrInFlight()
		h.log.Info("hub: client released job",
			"request_id", in.RequestID,
			"client_id", client.ID,
			"reason", in.Reason,
		)
		// A worker whose local API holds the slot hands the job back to run
		// elsewhere. That is no failure of the job, so it costs no attempt —
		// but only while the worker reports local load, which also keeps the
		// scheduler from handing it straight back.
		if in.Reason == types.ReleaseBusy && client.localBusy.Load() > 0 && !rec.ProducedOutput() && h.OnRelease != nil {
			req := rec.Req
			if req.RequestedModel != "" {
				req.Model = req.RequestedModel
			}
			h.OnRelease(req)
			if h.OnAvailable != nil {
				h.OnAvailable()
			}
			return
		}
		req := retryRequest(rec.Req)
		// Re-dispatch on release (e.g. graceful shutdown), but only while
		// attempts remain and no output was delivered — otherwise a client that
		// deterministically releases a job would bounce it between queue and
		// client forever, and a partial stream must not be retried.
		if req.Attempts < MaxAttempts && !rec.ProducedOutput() && h.OnRelease != nil {
			h.OnRelease(req)
		} else if h.OnError != nil {
			h.OnError(types.ErrorMsg{
				Type:      "error",
				RequestID: req.ID,
				Message:   "client released job without completing it: " + in.Reason,
			})
		}
		if h.OnAvailable != nil {
			h.OnAvailable()
		}
	}
}

// retryRequest prepares an in-flight request to go back on the queue after a
// failed attempt: it counts the attempt and restores the model name the caller
// originally asked for.
//
// Restoring the name matters because the scheduler rewrites Model to a concrete
// model at dispatch. Without this, a request that came in under an alias would be
// pinned to whichever target failed, spend every remaining attempt on that same
// model, and never reach a lower-preference fallback tier. Requests predating
// this field (no RequestedModel) keep their concrete model, as before.
func retryRequest(req types.InferenceRequest) types.InferenceRequest {
	req.Attempts++
	if req.RequestedModel != "" {
		req.Model = req.RequestedModel
	}
	return req
}

// SendToClient sends a JSON-encodable message to the client with the given ID.
// Returns false if the client is not connected or the send buffer is full.
func (h *Hub) SendToClient(clientID string, msg any) bool {
	h.mu.RLock()
	client, ok := h.clients[clientID]
	h.mu.RUnlock()
	if !ok {
		return false
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return false
	}
	client.sendMu.Lock()
	defer client.sendMu.Unlock()
	if client.sendClosed {
		return false
	}
	select {
	case client.send <- data:
		return true
	default:
		h.log.Warn("hub: send buffer full", "client_id", clientID)
		return false
	}
}

// AvailableModels returns the set of all models currently served by clients with available capacity.
func (h *Hub) AvailableModels() map[string]bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	models := make(map[string]bool)
	for _, c := range h.clients {
		if c.hasRoom() {
			for m := range c.Models {
				models[m] = true
			}
		}
	}
	return models
}

// AvailableClientList returns a snapshot of clients that have spare capacity.
// The returned Models map is safe to read without holding the hub lock.
func (h *Hub) AvailableClientList() []ClientSummary {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []ClientSummary
	for _, c := range h.clients {
		if c.Models == nil || !c.hasRoom() {
			continue
		}
		models := make(map[string]bool, len(c.Models))
		for k, v := range c.Models {
			models[k] = v
		}
		ownerSlots := make(map[string]int, len(c.OwnerSlots))
		for k, v := range c.OwnerSlots {
			ownerSlots[k] = v
		}
		ctxSizes := make(map[string]int, len(c.ModelContextSizes))
		for k, v := range c.ModelContextSizes {
			ctxSizes[k] = v
		}
		var modalities map[string][]string
		if len(c.ModelModalities) > 0 {
			modalities = make(map[string][]string, len(c.ModelModalities))
			for k, v := range c.ModelModalities {
				modalities[k] = v
			}
		}
		var native map[string][]string
		if len(c.ModelNative) > 0 {
			native = make(map[string][]string, len(c.ModelNative))
			for k, v := range c.ModelNative {
				native[k] = v
			}
		}
		out = append(out, ClientSummary{
			ID:                c.ID,
			Owner:             c.Owner,
			Token:             c.Token,
			Models:            models,
			MaxConcurrent:     c.MaxConcurrent,
			InFlight:          c.Busy(),
			LocalBusy:         int(c.localBusy.Load()),
			ModelContextSizes: ctxSizes,
			OwnerSlots:        ownerSlots,
			ModelModalities:   modalities,
			ModelNative:       native,
		})
	}
	return out
}

// AvailableSlotsByModel reports, for every model currently served by a
// connected client, how many inference slots the given owner could acquire
// right now and the caller-usable capacity ceiling. It mirrors the scheduler's
// dispatch accounting: an owner may take any free slot on its own clients,
// while a non-owner is bounded by each client's per-model OwnerSlots
// reservation. Models served only by clients exclusively reserved to other
// owners yield TotalSlots == 0 for this caller (no access).
func (h *Hub) AvailableSlotsByModel(owner string) []types.ModelSlots {
	h.mu.RLock()
	defer h.mu.RUnlock()

	type acc struct {
		available int
		total     int
		ctx       int
	}
	byModel := make(map[string]*acc)
	at := func(model string) *acc {
		a := byModel[model]
		if a == nil {
			a = &acc{}
			byModel[model] = a
		}
		return a
	}

	for _, c := range h.clients {
		if c.Models == nil {
			continue // not yet registered
		}
		free := c.MaxConcurrent - c.Busy()
		if free < 0 || c.draining.Load() {
			free = 0
		}
		for m := range c.Models {
			a := at(m)
			if c.ModelContextSizes[m] > a.ctx {
				a.ctx = c.ModelContextSizes[m]
			}
			if owner == c.Owner {
				// The client owner is not subject to its own reservation and may
				// use any free slot, whoever currently holds the others.
				a.total += c.MaxConcurrent
				a.available += free
				continue
			}
			// Non-owner: capped by MaxConcurrent minus slots reserved for the
			// client's owner on this model, then by how many non-owner jobs are
			// already running, then by the overall free-slot count.
			reserved, ok := c.OwnerSlots[m]
			if !ok {
				reserved = c.OwnerSlots["*"] // default for models not listed
			}
			nonOwnerCap := c.MaxConcurrent - reserved
			if nonOwnerCap <= 0 {
				continue // exclusively reserved for the client owner
			}
			a.total += nonOwnerCap
			used := 0
			for id := range h.jobsByClient[c.ID] {
				if rec, ok := h.jobs[id]; ok && rec.Req.Owner != c.Owner && rec.Req.Model == m {
					used++
				}
			}
			remaining := nonOwnerCap - used
			if remaining > free {
				remaining = free
			}
			if remaining > 0 {
				a.available += remaining
			}
		}
	}

	out := make([]types.ModelSlots, 0, len(byModel))
	for m, a := range byModel {
		out = append(out, types.ModelSlots{
			Model:          m,
			AvailableSlots: a.available,
			TotalSlots:     a.total,
			ContextSize:    a.ctx,
		})
	}
	return out
}

// MaxContextForModel returns the largest n_ctx reported by any connected and registered
// client serving model (or any of its aliases). Checks all clients, not just available
// ones, so a busy client with large context still counts. Returns 0 if no client is
// connected for this model or no context sizes have been reported.
// ModelAttrs describes a concrete model for access policies: its largest
// context window, the input modalities any live client advertises for it,
// and what serves it — "llama.cpp", "shim", "router" (an older llmesh
// router still connecting as a client, from before federation was removed),
// "mixed" when clients disagree, or absent when no client said.
func (h *Hub) ModelAttrs(model string) map[string]any {
	h.mu.RLock()
	defer h.mu.RUnlock()
	ctx := 0
	mods := map[string]bool{}
	kinds := map[string]bool{}
	for _, c := range h.clients {
		if c.Models == nil || !c.Models[model] {
			continue
		}
		if n := c.ModelContextSizes[model]; n > ctx {
			ctx = n
		}
		for _, m := range c.ModelModalities[model] {
			mods[m] = true
		}
		switch {
		case strings.HasPrefix(c.Version, "router/"):
			kinds["router"] = true
		case c.Kind != "":
			kinds[c.Kind] = true
		default:
			kinds[""] = true
		}
	}
	out := map[string]any{}
	if ctx > 0 {
		out["context_size"] = float64(ctx)
	}
	if len(mods) > 0 {
		list := make([]string, 0, len(mods))
		for m := range mods {
			list = append(list, m)
		}
		sort.Strings(list)
		out["modalities"] = list
	}
	// One unreported worker makes the kind unknown rather than guessed, so a
	// rule keyed on it cannot be satisfied by a worker that never said.
	if len(kinds) == 1 && !kinds[""] {
		for k := range kinds {
			out["served_by_kind"] = k
		}
	} else if len(kinds) > 1 && !kinds[""] {
		out["served_by_kind"] = "mixed"
	}
	return out
}

func (h *Hub) MaxContextForModel(model string, aliases map[string][]string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	best := 0
	check := func(name string) {
		for _, c := range h.clients {
			if c.Models != nil && c.Models[name] && c.ModelContextSizes[name] > best {
				best = c.ModelContextSizes[name]
			}
		}
	}
	check(model)
	for _, target := range aliases[model] {
		check(target)
	}
	return best
}

// ModelModalityVerdict reports, across all connected clients serving model (or
// its aliases), whether any client is compatible with the required non-text
// modalities and whether any client's capabilities are unknown. The handler
// fast-fails a request only when it is certain no client can serve it: a capable
// client means serve, an unknown-capability client means let it try, and only
// when every serving client positively lacks a required modality is the request
// rejected. This keeps pass-through working for backends that never report
// their capabilities. Returns (true, false) when nothing is required.
// ModelTakesNative reports whether a connected client serves model, or one
// of its alias targets, with format taken verbatim. "any" checks every model.
func (h *Hub) ModelTakesNative(model string, aliases map[string][]string, format string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	takes := func(name string) bool {
		for _, c := range h.clients {
			if c.Models == nil {
				continue
			}
			if name == "any" {
				for m := range c.Models {
					if slices.Contains(c.ModelNative[m], format) {
						return true
					}
				}
				continue
			}
			if c.Models[name] && slices.Contains(c.ModelNative[name], format) {
				return true
			}
		}
		return false
	}
	if takes(model) {
		return true
	}
	for _, target := range aliases[model] {
		if takes(target) {
			return true
		}
	}
	return false
}

func (h *Hub) ModelModalityVerdict(model string, aliases map[string][]string, required []string) (anyCompatible, anyUnknown bool) {
	if len(required) == 0 {
		return true, false
	}
	// "any" can resolve to any served model; don't hard-reject it here — leave
	// routing to the scheduler, which skips known-incompatible clients.
	if model == "any" {
		return false, true
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	check := func(name string) {
		for _, c := range h.clients {
			if c.Models == nil || !c.Models[name] {
				continue
			}
			adv := c.ModelModalities[name]
			if len(adv) == 0 {
				anyUnknown = true
				continue
			}
			if types.ModalitiesCompatible(adv, required) {
				anyCompatible = true
			}
		}
	}
	check(model)
	for _, target := range aliases[model] {
		check(target)
	}
	return anyCompatible, anyUnknown
}

// ActiveModels returns all model names currently advertised by connected clients.
func (h *Hub) ActiveModels() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[string]bool)
	for _, c := range h.clients {
		for m := range c.Models {
			seen[m] = true
		}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	return out
}

// ActiveModelInfos returns ModelInfo for all models advertised by connected clients.
// When multiple clients serve the same model, the largest reported sizes win.
func (h *Hub) ActiveModelInfos() []types.ModelInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	ctxSizes := make(map[string]int)
	ctxTrain := make(map[string]int)
	modalities := make(map[string]map[string]bool) // model → set of advertised modalities
	for _, c := range h.clients {
		for m := range c.Models {
			if _, ok := ctxSizes[m]; !ok {
				ctxSizes[m] = 0
				ctxTrain[m] = 0
			}
			if c.ModelContextSizes[m] > ctxSizes[m] {
				ctxSizes[m] = c.ModelContextSizes[m]
			}
			if c.ModelContextTrainSizes[m] > ctxTrain[m] {
				ctxTrain[m] = c.ModelContextTrainSizes[m]
			}
			for _, mod := range c.ModelModalities[m] {
				if modalities[m] == nil {
					modalities[m] = make(map[string]bool)
				}
				modalities[m][mod] = true
			}
		}
	}
	out := make([]types.ModelInfo, 0, len(ctxSizes))
	for m := range ctxSizes {
		var mods []string
		for mod := range modalities[m] {
			mods = append(mods, mod)
		}
		sort.Strings(mods)
		out = append(out, types.ModelInfo{Name: m, ContextSize: ctxSizes[m], ContextTrain: ctxTrain[m], Modalities: mods})
	}
	return out
}

// ModelActivity is a live view of one model across the connected fleet: the
// capacity advertised for it and what that capacity is doing right now.
type ModelActivity struct {
	Model string
	// Clients is how many connected clients advertise this model. Zero is
	// possible and transient: a job outlives its client until the lease expires.
	Clients int
	// TotalSlots is the combined concurrency of those clients. A client serving
	// several models contributes its whole concurrency to each, because slots are
	// shared rather than partitioned per model. Read it as the ceiling this model
	// could reach with nothing else running, not as a reservation.
	TotalSlots int
	// PromptProcessing and Decoding split the in-flight jobs by phase. A job that
	// has produced no output yet is still evaluating the prompt; one that has is
	// generating. Their sum is how many slots the model is currently occupying.
	PromptProcessing int
	Decoding         int
	// ContextSize is the largest context window advertised for the model, and
	// Modalities the union of the input modalities advertised for it.
	ContextSize int
	Modalities  []string
}

// Busy is the number of slots this model currently occupies.
func (a ModelActivity) Busy() int { return a.PromptProcessing + a.Decoding }

// ActivityByModel reports every model the fleet is serving, with its live phase
// breakdown. Sorted by model name.
//
// Capacity and in-flight work are read under one lock so the two cannot
// disagree: composing the existing per-model slot and job accessors would let a
// dispatch land between the calls and report a model as busier than its own
// capacity. Carries nothing client-identifying, so it is safe to serve publicly.
func (h *Hub) ActivityByModel() []ModelActivity {
	h.mu.RLock()
	defer h.mu.RUnlock()

	type acc struct {
		clients    int
		totalSlots int
		prefill    int
		decoding   int
		ctx        int
		modalities map[string]bool
	}
	byModel := make(map[string]*acc)
	at := func(model string) *acc {
		a := byModel[model]
		if a == nil {
			a = &acc{modalities: make(map[string]bool)}
			byModel[model] = a
		}
		return a
	}

	for _, c := range h.clients {
		if c.Models == nil {
			continue // connected but not yet registered
		}
		for m := range c.Models {
			a := at(m)
			a.clients++
			a.totalSlots += c.MaxConcurrent
			if sz := c.ModelContextSizes[m]; sz > a.ctx {
				a.ctx = sz
			}
			for _, mod := range c.ModelModalities[m] {
				a.modalities[mod] = true
			}
		}
	}

	for _, rec := range h.jobs {
		// FirstChunkAt reads an atomic on the shared live stats, so it is current
		// even though the job record itself was copied into the map at dispatch.
		if rec.FirstChunkAt() == nil {
			at(rec.Req.Model).prefill++
		} else {
			at(rec.Req.Model).decoding++
		}
	}

	out := make([]ModelActivity, 0, len(byModel))
	for m, a := range byModel {
		mods := make([]string, 0, len(a.modalities))
		for mod := range a.modalities {
			mods = append(mods, mod)
		}
		sort.Strings(mods)
		out = append(out, ModelActivity{
			Model:            m,
			Clients:          a.clients,
			TotalSlots:       a.totalSlots,
			PromptProcessing: a.prefill,
			Decoding:         a.decoding,
			ContextSize:      a.ctx,
			Modalities:       mods,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// IncrInFlight increments the in-flight counter for clientID.
// No-op if the client is not connected.
func (h *Hub) IncrInFlight(clientID string) {
	h.mu.RLock()
	client, ok := h.clients[clientID]
	h.mu.RUnlock()
	if ok {
		client.IncrInFlight()
	}
}

// DecrInFlight decrements the in-flight counter for clientID.
// No-op if the client is not connected. Used to undo a prior IncrInFlight
// when a job could not be delivered (e.g. send buffer full).
func (h *Hub) DecrInFlight(clientID string) {
	h.mu.RLock()
	client, ok := h.clients[clientID]
	h.mu.RUnlock()
	if ok {
		client.DecrInFlight()
	}
}

// TrackJob registers an in-flight job for the given client. Called by the
// scheduler immediately before the job is put on the wire, because a client can
// reply faster than the dispatching goroutine returns: tracking afterwards leaves
// a window in which the completion arrives for a job the hub cannot see, so its
// slot is never released and its performance is never recorded. Returns false if
// the client is no longer connected — in that case the job is not tracked and the
// caller must requeue it, so a job aimed at a dead connection is never lost.
func (h *Hub) TrackJob(clientID string, req types.InferenceRequest) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clients[clientID]
	if !ok {
		return false // connection dropped between dispatch and tracking
	}
	token := c.Token
	clientOwner := c.Owner
	now := time.Now()
	h.jobs[req.ID] = InFlightRecord{
		ClientID:     clientID,
		ClientToken:  token,
		ClientOwner:  clientOwner,
		ClientName:   c.Name,
		Req:          req,
		DispatchedAt: now,
		LeaseExpiry:  now.Add(LeaseDuration),
		live:         &jobLiveStats{},
	}
	// Record time from enqueue to dispatch (queue wait latency).
	if h.Latency != nil {
		h.Latency.RecordQueueWait(req.Model, now.Sub(req.EnqueuedAt))
	}
	if _, ok := h.jobsByClient[clientID]; !ok {
		h.jobsByClient[clientID] = make(map[string]struct{})
	}
	h.jobsByClient[clientID][req.ID] = struct{}{}
	return true
}

// untrackJob removes the job record for requestID, but only if it is currently
// held by clientID. Returns the removed record and true when the record existed
// and belonged to clientID; otherwise a zero record and false. Verifying the
// holder prevents a stale message from a previous attempt (after the request was
// re-dispatched to another client with the same ID) from untracking the new
// attempt's record and corrupting in-flight accounting. Callers must only
// DecrInFlight when this returns true.
func (h *Hub) untrackJob(requestID, clientID string) (InFlightRecord, bool) {
	h.mu.Lock()
	rec, existed := h.jobs[requestID]
	if !existed || rec.ClientID != clientID {
		h.mu.Unlock()
		return InFlightRecord{}, false
	}
	delete(h.jobs, requestID)
	delete(h.jobsByClient[rec.ClientID], requestID)
	h.mu.Unlock()
	if h.Latency != nil {
		h.Latency.RecordDuration(rec.Req.Model, time.Since(rec.DispatchedAt))
	}
	return rec, true
}

// UntrackJob removes a job record the caller had tracked but could not hand to
// the client, so a failed send does not leave a phantom in-flight job that only
// the lease reaper would clear. Silently does nothing if the record is gone or
// belongs to another client.
// Returns true when this caller held the record and removed it, which is what
// makes it safe to re-queue the request: exactly one actor gets that answer.
func (h *Hub) UntrackJob(clientID, requestID string) bool {
	_, ok := h.untrackJob(requestID, clientID)
	return ok
}

// millis converts a duration to fractional milliseconds, clamping negatives to
// zero so a nonsensical interval never pollutes an average.
func millis(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(d) / float64(time.Millisecond)
}

// recordPerf derives one performance sample from a completed job and hands it to
// the recorder. Called once per successfully finished request, after untracking.
//
// Prompt-evaluation and generation speed come from the backend's own timings when
// it reported them, because those exclude queueing and network transit and are the
// only source that works for non-streaming requests. Failing that, the router
// falls back to what it observed from the outside — dispatch to first token as
// prefill, first token to done as decode — which is meaningful only while
// streaming, since a batch response arrives as a single chunk at the end.
func (h *Hub) recordPerf(rec InFlightRecord, usage *types.UsageInfo, doneAt time.Time) {
	if h.Perf == nil && h.Latency == nil {
		return
	}
	s := PerfSample{
		Owner:    rec.Req.Owner,
		KeyLabel: rec.Req.APIKeyLabel,
		Model:    rec.Req.Model,
		Client:   rec.ClientLabel(),
		QueueMS:  millis(rec.DispatchedAt.Sub(rec.Req.EnqueuedAt)),
		TotalMS:  millis(doneAt.Sub(rec.Req.EnqueuedAt)),
	}

	// TTFT is measured from dispatch, not from enqueue, matching the /metrics
	// histogram, the in-flight jobs view, and what the term normally means in
	// serving: the model's time to first token, with scheduler backlog excluded.
	// Queue wait is reported separately, so the two add up to what the caller
	// waited rather than double-counting it.
	//
	// Streaming only, which is FirstTokenAt's whole job — see there for why a
	// batch response has no first-token signal to measure.
	firstToken := rec.FirstTokenAt()
	if firstToken != nil {
		s.TTFTMS = millis(firstToken.Sub(rec.DispatchedAt))
	}

	if usage != nil && usage.Timings.Usable() {
		t := usage.Timings
		s.FromBackend = true
		if t.PromptN > 0 && t.PromptMS > 0 {
			s.PrefillMS, s.PrefillTokens = t.PromptMS, t.PromptN
		}
		if t.PredictedN > 0 && t.PredictedMS > 0 {
			s.DecodeMS, s.DecodeTokens = t.PredictedMS, t.PredictedN
		}
	} else if firstToken != nil && usage != nil {
		// Prompt tokens served from cache were never evaluated, so charging them
		// to the prefill window would overstate throughput — sometimes wildly, on
		// a full cache hit. Subtracting them matches what a backend's own prompt_n
		// counts, keeping the two sources comparable.
		if evaluated := usage.PromptTokens - usage.CacheReadTokens; evaluated > 0 {
			s.PrefillMS, s.PrefillTokens = millis(firstToken.Sub(rec.DispatchedAt)), evaluated
		}
		if usage.CompletionTokens > 0 {
			s.DecodeMS, s.DecodeTokens = millis(doneAt.Sub(*firstToken)), usage.CompletionTokens
		}
	}

	// The same two throughput figures also feed the /metrics histograms, which
	// give percentiles over a short window that the hourly buckets cannot.
	if h.Latency != nil {
		if s.PrefillMS > 0 && s.PrefillTokens > 0 {
			h.Latency.RecordPromptThroughput(rec.Req.Model, float64(s.PrefillTokens)/(s.PrefillMS/1000))
		}
		if s.DecodeMS > 0 && s.DecodeTokens > 0 {
			h.Latency.RecordGenThroughput(rec.Req.Model, float64(s.DecodeTokens)/(s.DecodeMS/1000))
		}
		// Tokens are recorded from the reported usage rather than the derived
		// prefill/decode figures above, which exclude cached prompt tokens and
		// drop out entirely when a backend reports no timings. What the window
		// should show is what the request actually consumed.
		if usage != nil {
			h.Latency.RecordTokens(rec.Req.Model, usage.PromptTokens, usage.CompletionTokens)
		}
	}
	if h.Perf != nil {
		h.Perf.RecordPerf(s)
	}
}

// LookupInFlightJob returns the in-flight record for requestID, if any.
func (h *Hub) LookupInFlightJob(requestID string) (InFlightRecord, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	rec, ok := h.jobs[requestID]
	return rec, ok
}

// InFlightJobsByClientID returns all currently tracked jobs for the given client connection.
func (h *Hub) InFlightJobsByClientID(clientID string) []InFlightRecord {
	h.mu.RLock()
	defer h.mu.RUnlock()
	reqIDs := h.jobsByClient[clientID]
	out := make([]InFlightRecord, 0, len(reqIDs))
	for id := range reqIDs {
		if rec, ok := h.jobs[id]; ok {
			out = append(out, rec)
		}
	}
	return out
}

// AllInFlightJobs returns a snapshot of all currently tracked in-flight jobs.
func (h *Hub) AllInFlightJobs() []InFlightRecord {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]InFlightRecord, 0, len(h.jobs))
	for _, rec := range h.jobs {
		out = append(out, rec)
	}
	return out
}

// CancelRequest untracks the in-flight job and sends a cancel message to the
// llmesh-client holding it. The slot is freed immediately rather than waiting
// for the 20-minute lease — this is the correct behaviour when the HTTP client
// has already given up (timeout or disconnect).
//
// If the request is not currently in-flight (already completed, expired, or
// never dispatched) the cancel message is still broadcast so any stale
// processing is stopped, but there is nothing to untrack.
func (h *Hub) CancelRequest(requestID string) {
	// Atomically remove the job record so we get the clientID for the decrement.
	h.mu.Lock()
	rec, existed := h.jobs[requestID]
	if existed {
		delete(h.jobs, requestID)
		delete(h.jobsByClient[rec.ClientID], requestID)
	}
	h.mu.Unlock()

	if existed {
		// Free the client slot immediately.
		h.mu.RLock()
		client, ok := h.clients[rec.ClientID]
		h.mu.RUnlock()
		if ok {
			client.DecrInFlight()
		}
		h.log.Info("hub: cancel freed slot", "request_id", requestID, "client_id", rec.ClientID)
		if h.OnAvailable != nil {
			h.OnAvailable()
		}
	}

	// Broadcast cancel so the llmesh-client stops processing (saves compute).
	// Clients not holding this request ID silently ignore it.
	msg := types.CancelMsg{Type: "cancel", RequestID: requestID}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	// A dropped cancel is worse than it looks: the slot was freed above, so the
	// scheduler will dispatch onto a worker that is still generating the
	// abandoned response. Name the client that missed it rather than letting
	// the oversubscription show up only as unexplained slowness. The send stays
	// non-blocking — stalling every other client behind one backed-up peer
	// would be the worse trade.
	var missed []string
	h.mu.RLock()
	for _, c := range h.clients {
		c.sendMu.Lock()
		if !c.sendClosed {
			select {
			case c.send <- data:
			default:
				missed = append(missed, c.ID)
			}
		}
		c.sendMu.Unlock()
	}
	h.mu.RUnlock()
	if len(missed) > 0 {
		h.log.Warn("hub: cancel not delivered, client send buffer full",
			"request_id", requestID, "client_ids", missed)
	}
}

// IsConnected reports whether a client with the given token is currently connected.
func (h *Hub) IsConnected(token string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.clients {
		if c.Token == token {
			return true
		}
	}
	return false
}

// LastSeenTime returns the last disconnect time for token, or zero if never connected.
func (h *Hub) LastSeenTime(token string) time.Time {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.lastSeen[token]
}

// ConnectedModels returns the union of models advertised by all connected clients with token.
func (h *Hub) ConnectedModels(token string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[string]bool)
	for _, c := range h.clients {
		if c.Token == token {
			for m := range c.Models {
				seen[m] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	return out
}

// ConnectedVersion returns the version string from any connected client with token.
// If multiple clients report different versions, returns "mixed".
func (h *Hub) ConnectedVersion(token string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var version string
	found := false
	for _, c := range h.clients {
		if c.Token != token {
			continue
		}
		// found, rather than version != "", marks the baseline. Using the empty
		// string for both "nothing seen yet" and "this client reported no
		// version" made the answer depend on map iteration order: for a token
		// with one versioned and one unversioned connection, seeing the blank
		// first adopted the version and returned it, while seeing the version
		// first found the blank disagreed and returned "mixed" — so the column
		// changed between refreshes with nothing having happened.
		if !found {
			version, found = c.Version, true
			continue
		}
		if c.Version != version {
			return "mixed"
		}
	}
	return version
}

// CloseByToken closes ALL WebSocket connections for clients with the given token.
func (h *Hub) CloseByToken(token string) {
	h.mu.RLock()
	var targets []*Client
	for _, c := range h.clients {
		if c.Token == token {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range targets {
		c.close()
	}
}

// SetClientOwnerSlots updates the OwnerSlots map for the given model on all currently
// connected clients that authenticated with the given token. Takes effect immediately
// for subsequent scheduler cycles; in-flight jobs are not affected.
// slots <= 0 removes the model key (restores full sharing for that model).
func (h *Hub) SetClientOwnerSlots(token, model string, slots int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.clients {
		if c.Token == token {
			if c.OwnerSlots == nil {
				c.OwnerSlots = make(map[string]int)
			}
			if slots <= 0 {
				delete(c.OwnerSlots, model)
			} else {
				c.OwnerSlots[model] = slots
			}
		}
	}
}

// JobRefsOn returns the owner and model of every job running on a client.
func (h *Hub) JobRefsOn(clientID string) []types.JobRef {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]types.JobRef, 0, len(h.jobsByClient[clientID]))
	for id := range h.jobsByClient[clientID] {
		if rec, ok := h.jobs[id]; ok {
			out = append(out, types.JobRef{Owner: rec.Req.Owner, Model: rec.Req.Model})
		}
	}
	return out
}

// TotalSlots returns the sum of MaxConcurrent across all registered clients.
func (h *Hub) TotalSlots() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	total := 0
	for _, c := range h.clients {
		if c.Models != nil {
			total += c.MaxConcurrent
		}
	}
	return total
}

// ActiveClientCount returns the number of currently connected clients.
func (h *Hub) ActiveClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// HasWorkerForModel reports whether any connected and registered client currently
// serves model (direct name, alias resolution, or the "any" pseudo-model).
func (h *Hub) HasWorkerForModel(model string, aliases map[string][]string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, c := range h.clients {
		if c.Models == nil {
			continue // not yet registered
		}
		if model == "any" {
			return true
		}
		if c.Models[model] {
			return true
		}
		for _, target := range aliases[model] {
			if c.Models[target] {
				return true
			}
		}
	}
	return false
}

// KeyInFlight returns the number of jobs currently in flight that were sent
// with the API key whose label is keyLabel ("owner/label", unique per key).
func (h *Hub) KeyInFlight(keyLabel string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, rec := range h.jobs {
		if rec.Req.APIKeyLabel == keyLabel {
			n++
		}
	}
	return n
}

// handleExpiredLeases scans all tracked jobs and reclaims slots for any whose
// LeaseDeadline has passed. Called by the lease reaper goroutine; also exposed
// for testing so tests can trigger it directly without waiting for the ticker.
func (h *Hub) handleExpiredLeases() {
	now := time.Now()

	h.mu.Lock()
	var expired []InFlightRecord
	for id, rec := range h.jobs {
		if rec.LeaseDeadline().Before(now) {
			expired = append(expired, rec)
			delete(h.jobs, id)
			delete(h.jobsByClient[rec.ClientID], id)
		}
	}
	h.mu.Unlock()

	if len(expired) == 0 {
		return
	}

	for _, rec := range expired {
		h.log.Warn("hub: lease expired, reclaiming slot",
			"request_id", rec.Req.ID,
			"client_id", rec.ClientID,
			"dispatched_at", rec.DispatchedAt,
			"silent_for", now.Sub(rec.LeaseDeadline().Add(-LeaseDuration)).String(),
		)
		h.DecrInFlight(rec.ClientID)
		// Cancel the job on the client (it may still be processing).
		h.SendToClient(rec.ClientID, types.CancelMsg{
			Type:      "cancel",
			RequestID: rec.Req.ID,
		})
		// The caller is still waiting. Not retried: the attempt had the whole
		// lease and another would most likely spend it the same way.
		if h.OnError != nil {
			h.OnError(types.ErrorMsg{
				Type:      "error",
				RequestID: rec.Req.ID,
				Message:   "the worker did not finish within the time allowed",
				Final:     true,
			})
		}
	}

	if h.OnAvailable != nil {
		h.OnAvailable()
	}
}

// StartLeaseReaper starts a background goroutine that calls handleExpiredLeases
// every 30 seconds. It runs until the process exits.
func (h *Hub) StartLeaseReaper() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			h.handleExpiredLeases()
		}
	}()
}

// ConnectedCountByToken returns the number of currently connected clients with the given token.
// TokenState is one client token's connection state at a single instant.
type TokenState struct {
	Connections int
	Models      []string  // union across the token's connections, sorted
	Version     string    // "mixed" when the connections disagree
	LastSeen    time.Time // zero if the token has never connected
}

// TokenStates returns the state of every token the hub knows about, keyed by
// token hash. A token absent from the result has never connected.
//
// This exists so a caller describing a whole fleet takes one lock instead of
// several per token. ConnectedCountByToken, ConnectedModels and
// ConnectedVersion each lock and walk every connection, so building a table
// row from all three both rescanned the map three times and read three
// separate instants: a client disconnecting midway through produced a row that
// called it connected while showing no models and no version. One pass cannot
// disagree with itself.
func (h *Hub) TokenStates() map[string]TokenState {
	h.mu.RLock()
	defer h.mu.RUnlock()

	out := make(map[string]TokenState, len(h.lastSeen)+len(h.clients))
	models := make(map[string]map[string]bool)
	// Whether a token has a baseline version yet, kept apart from the version
	// itself for the reason ConnectedVersion explains: a blank is a real value,
	// not an absence.
	versioned := make(map[string]bool)

	for _, c := range h.clients {
		st := out[c.Token]
		st.Connections++
		if !versioned[c.Token] {
			st.Version = c.Version
			versioned[c.Token] = true
		} else if st.Version != c.Version {
			st.Version = "mixed"
		}
		out[c.Token] = st

		if models[c.Token] == nil {
			models[c.Token] = make(map[string]bool, len(c.Models))
		}
		for m := range c.Models {
			models[c.Token][m] = true
		}
	}

	for token, seen := range models {
		if len(seen) == 0 {
			continue
		}
		list := make([]string, 0, len(seen))
		for m := range seen {
			list = append(list, m)
		}
		sort.Strings(list)
		st := out[token]
		st.Models = list
		out[token] = st
	}

	for token, ts := range h.lastSeen {
		st := out[token]
		st.LastSeen = ts
		out[token] = st
	}
	return out
}

func (h *Hub) ConnectedCountByToken(token string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	count := 0
	for _, c := range h.clients {
		if c.Token == token {
			count++
		}
	}
	return count
}

// ConnectedClientInfo holds a snapshot of a connected client for display.
type ConnectedClientInfo struct {
	ID                     string
	Name                   string
	Version                string
	Models                 []string
	ModelContextSizes      map[string]int
	ModelContextTrainSizes map[string]int
	MaxConcurrent          int
	InFlight               int
	OwnerSlots             map[string]int // model → slots reserved for owner; 0/unset = fully shared
}

// ConnectedClientsByToken returns a snapshot of all currently connected clients
// that authenticated with the given token.
func (h *Hub) ConnectedClientsByToken(token string) []ConnectedClientInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []ConnectedClientInfo
	for _, c := range h.clients {
		if c.Token == token {
			var models []string
			for m := range c.Models {
				models = append(models, m)
			}
			sort.Strings(models)
			ownerSlots := make(map[string]int, len(c.OwnerSlots))
			for k, v := range c.OwnerSlots {
				ownerSlots[k] = v
			}
			out = append(out, ConnectedClientInfo{
				ID:                     c.ID,
				Name:                   c.Name,
				Version:                c.Version,
				Models:                 models,
				ModelContextSizes:      c.ModelContextSizes,
				ModelContextTrainSizes: c.ModelContextTrainSizes,
				MaxConcurrent:          c.MaxConcurrent,
				InFlight:               c.InFlight(),
				OwnerSlots:             ownerSlots,
			})
		}
	}
	// One token can hold several connections, so this is a list whose order the
	// page renders in. Map iteration would reshuffle it on every render; sort so
	// a reload does not appear to move machines around.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ConnectionLoad is one connected client's live slot usage, without anything
// that identifies who is behind it beyond the owner the caller is filtered on.
type ConnectionLoad struct {
	// ID is the connection's unique identity. Name is only unique within an
	// owner (client_tokens is UNIQUE(owner, name)) and not even that while a
	// reconnecting client's old socket is still being reaped, so anything
	// addressing one connection out of many has to key on this.
	ID            string
	Name          string
	Owner         string
	InFlight      int
	MaxConcurrent int
}

// ConnectionsLoad reports current slot usage per connected client, for the
// portal's live capacity display. Read under one lock so a client's in-flight
// count cannot be paired with a concurrency limit it no longer has.
func (h *Hub) ConnectionsLoad() []ConnectionLoad {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]ConnectionLoad, 0, len(h.clients))
	for _, c := range h.clients {
		if c.Models == nil {
			continue // connected but not yet registered
		}
		out = append(out, ConnectionLoad{
			ID:            c.ID,
			Name:          c.Name,
			Owner:         c.Owner,
			InFlight:      int(c.InFlight()),
			MaxConcurrent: c.MaxConcurrent,
		})
	}
	// Name ties are real (two machines on one token, or a reconnect racing the
	// reap of its own dead socket), so break them on ID to keep the order stable
	// between polls rather than letting map iteration decide.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}
