// router/internal/correlation/store.go
package correlation

import (
	"hash/fnv"
	"log/slog"
	"sync"
	"time"

	"llmesh/pkg/types"
)

// chanBuffer is the per-request chunk buffer. It absorbs the gap between a
// worker that emits tokens in bursts and a handler that does a write plus a
// flush per chunk. Sized for roughly a minute of a fast worker's output so a
// routine stall never reaches SendGrace. The channel holds pointers because
// every request allocates the whole buffer, queued ones too: held by value it
// came to 440 KB each.
const chanBuffer = 2048

// SendGrace is how long a handler may take nothing from a full buffer before
// Send reports SendFull, which cancels the generation. A stalled TCP window, a
// proxy hiccup or a loaded box can hold a healthy response up for seconds, and
// the longer the generation the likelier it is to meet one such stall.
//
// Send itself never waits. It runs on the client's WebSocket read goroutine,
// so waiting there for one caller who has stopped reading would hold up every
// other job on that client. What does not fit is kept aside meanwhile.
var SendGrace = 15 * time.Second

// maxSpill bounds the chunks kept aside for one handler.
const maxSpill = 64 << 10

// SendResult indicates the outcome of a Send call.
type SendResult int

const (
	SendOK       SendResult = iota // chunk delivered to handler
	SendNotFound                   // no handler registered (timed out, cancelled, or completed)
	SendFull                       // handler channel full — caller should cancel the request
)

// shardCount is the number of independent locks/maps the store is split across.
// Send is called once per streamed token across all in-flight requests, so a
// single global mutex would serialise all token delivery. Sharding by requestID
// spreads that contention. Must be a power of two for the mask in shardFor.
const shardCount = 32

// entry is one registered handler's delivery channel plus the bookkeeping that
// lets catchUp wait on a full buffer without racing the close.
//
// catchUp can park on ch for as long as the handler likes, so closing ch out from under it
// would be a data race on the channel itself — not something recover() makes
// safe. Instead a closing caller closes done first, which releases any parked
// sender, waits for senders to leave, and only then closes ch.
type entry struct {
	ch   chan *types.ChunkMsg
	done chan struct{}
	// senders counts Sends between their lookup and their return, and catchUp
	// while it runs. Incremented
	// under the shard lock, so once a closer has removed the entry from the map
	// no further sender can join.
	senders sync.WaitGroup

	mu     sync.Mutex
	behind bool              // catchUp is running, so chunks go through spill
	spill  []*types.ChunkMsg // what did not fit in ch, oldest first
	moved  time.Time         // when the handler last made room, once behind
}

// close releases the entry: parked senders wake, and ch is closed once they
// have all left. Callers must have already removed e from the shard map.
func (e *entry) close() {
	close(e.done)
	e.senders.Wait()
	close(e.ch)
}

type shard struct {
	mu      sync.Mutex
	entries map[string]*entry
}

// Store maps requestIDs to channels through which result chunks are delivered to HTTP handlers.
// The map is sharded by requestID to avoid a single lock on the per-token hot path.
type Store struct {
	shards [shardCount]shard
	log    *slog.Logger
}

func New(log *slog.Logger) *Store {
	if log == nil {
		log = slog.Default()
	}
	s := &Store{log: log}
	for i := range s.shards {
		s.shards[i].entries = make(map[string]*entry)
	}
	return s
}

// shardFor returns the shard responsible for requestID.
func (s *Store) shardFor(requestID string) *shard {
	h := fnv.New32a()
	h.Write([]byte(requestID))
	return &s.shards[h.Sum32()&(shardCount-1)]
}

// Create registers a new result channel for requestID. The channel is buffered.
// The caller is responsible for calling Delete when done.
// If an entry for requestID already exists (e.g. a duplicate job from a misbehaving
// upstream), the existing channel is returned rather than overwriting it, so the
// first goroutine's channel is never orphaned.
func (s *Store) Create(requestID string) <-chan *types.ChunkMsg {
	sh := s.shardFor(requestID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e, exists := sh.entries[requestID]; exists {
		return e.ch
	}
	e := &entry{
		ch:   make(chan *types.ChunkMsg, chanBuffer),
		done: make(chan struct{}),
	}
	sh.entries[requestID] = e
	return e.ch
}

// Send delivers a chunk to the waiting HTTP handler for the given requestID.
// Returns SendOK on success, SendNotFound if no handler is registered, or
// SendFull if the handler's channel is full (caller should cancel the request
// to avoid silently truncating the response stream).
func (s *Store) Send(msg types.ChunkMsg) SendResult {
	sh := s.shardFor(msg.RequestID)
	sh.mu.Lock()
	e, found := sh.entries[msg.RequestID]
	if found {
		// Joining the wait group under the shard lock is what makes the close
		// safe: a closer removes the entry under this same lock before waiting,
		// so it can never miss a sender.
		e.senders.Add(1)
	}
	sh.mu.Unlock()
	if !found {
		return SendNotFound
	}
	defer e.senders.Done()

	e.mu.Lock()
	if !e.behind {
		select {
		case e.ch <- &msg:
			e.mu.Unlock()
			return SendOK
		case <-e.done:
			e.mu.Unlock()
			return SendNotFound
		default:
		}
		e.behind, e.moved = true, time.Now()
		e.senders.Add(1) // while this Send still holds its own
		go e.catchUp()
	}
	if time.Since(e.moved) < SendGrace && len(e.spill) < maxSpill {
		e.spill = append(e.spill, &msg)
		e.mu.Unlock()
		return SendOK
	}
	waiting := len(e.spill)
	e.mu.Unlock()

	s.log.Warn("correlation: handler backpressure, cancelling request",
		"request_id", msg.RequestID, "done", msg.Done, "chunks_waiting", chanBuffer+waiting)
	// Drop the entry now. The handler finishes what is in the channel, finds
	// it closed, and reports the truncation.
	sh.mu.Lock()
	owned := sh.entries[msg.RequestID] == e
	if owned {
		delete(sh.entries, msg.RequestID)
	}
	sh.mu.Unlock()
	if owned {
		go e.close() // waits for this Send, among others, to return
	}
	return SendFull
}

// catchUp feeds the channel from the spill, in order, until none is left.
func (e *entry) catchUp() {
	defer e.senders.Done()
	for {
		e.mu.Lock()
		if len(e.spill) == 0 {
			e.spill, e.behind = nil, false
			e.mu.Unlock()
			return
		}
		msg := e.spill[0]
		e.spill[0] = nil
		e.spill = e.spill[1:]
		e.mu.Unlock()
		select {
		case e.ch <- msg:
			e.mu.Lock()
			e.moved = time.Now()
			e.mu.Unlock()
		case <-e.done:
			return
		}
	}
}

// Has reports whether a handler is waiting for requestID.
func (s *Store) Has(requestID string) bool {
	sh := s.shardFor(requestID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	_, ok := sh.entries[requestID]
	return ok
}

// Delete removes the channel for requestID and closes it to unblock any reader.
// The HTTP handler's reader loop will receive a zero-value ChunkMsg when the channel closes,
// but it should check Done:true or use a context timeout as its primary termination signal.
func (s *Store) Delete(requestID string) {
	sh := s.shardFor(requestID)
	sh.mu.Lock()
	e, ok := sh.entries[requestID]
	delete(sh.entries, requestID)
	sh.mu.Unlock()
	if ok {
		e.close()
	}
}

// DrainAll sends a terminal error chunk to every registered handler then closes
// all channels. Calling this during shutdown unblocks all waiting SSE handlers
// so the HTTP server can drain cleanly; reason is what callers are told. Returns the number of entries drained.
func (s *Store) DrainAll(reason string) int {
	drained := 0
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		snapshot := sh.entries
		sh.entries = make(map[string]*entry)
		sh.mu.Unlock()

		for id, e := range snapshot {
			select {
			case e.ch <- &types.ChunkMsg{
				Type:         "chunk",
				RequestID:    id,
				Done:         true,
				FinishReason: "error",
				Error:        reason,
			}:
			default:
			}
			e.close()
		}
		drained += len(snapshot)
	}
	return drained
}
