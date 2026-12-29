package queue

import (
	"llmesh/pkg/types"
	"sync"
	"time"
)

// Queue is a thread-safe priority queue.
// Requests are ordered by priority (lower = higher priority), then by EnqueuedAt (FIFO within tier).
type Queue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	items    []types.InferenceRequest
	byID     map[string]int // requestID → index in items; kept in sync via pushLocked/removeAt
	MaxDepth int            // 0 = unlimited
}

// New creates and returns an empty Queue.
func New() *Queue {
	q := &Queue{byID: make(map[string]int)}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// pushLocked appends req and records its index, or replaces the queued request
// that already carries this ID. Caller must hold q.mu.
//
// Replacing rather than appending keeps one entry per ID, which the byID index
// requires: appending a second entry would leave byID pointing at only one of
// them, and removing that one would delete the sole index entry and strand the
// other. The stranded copy stays visible to PeekBestForClient, which scans
// items directly, but PopByID can never remove it — so the scheduler selects
// it, fails to pop it, and selects it again forever.
//
// Superseding is also the right semantic for the callers that can collide: a
// re-queue after a client disconnect or a retry re-pushes the same request, and
// the newer copy carries the current attempt count.
// An empty ID is not an identity, so such requests are always appended rather
// than collapsed onto one another.
func (q *Queue) pushLocked(req types.InferenceRequest) {
	if req.ID != "" {
		if i, ok := q.byID[req.ID]; ok {
			q.items[i] = req
			return
		}
	}
	q.byID[req.ID] = len(q.items)
	q.items = append(q.items, req)
}

// removeAt removes the item at index i using swap-and-pop (O(1)).
// Caller must hold q.mu. The slice order is not preserved, but all
// selection methods (PeekBestForClient, popBestLocked) scan the whole
// slice and pick by priority+FIFO, so order is irrelevant for correctness.
// The index entry is dropped before the moved item is re-indexed, so that a
// moved item sharing the removed item's ID keeps a valid index instead of
// having it deleted straight afterwards. IDs are unique in practice — see
// pushLocked — but this is the ordering that makes the byID invariant hold
// regardless, including for the empty IDs a misbehaving upstream can send.
func (q *Queue) removeAt(i int) types.InferenceRequest {
	req := q.items[i]
	last := len(q.items) - 1
	delete(q.byID, req.ID)
	if i != last {
		q.items[i] = q.items[last]
		q.byID[q.items[i].ID] = i
	}
	q.items = q.items[:last]
	return req
}

// Push adds a request unconditionally (used for internal re-queues).
func (q *Queue) Push(req types.InferenceRequest) {
	q.mu.Lock()
	q.pushLocked(req)
	q.cond.Signal()
	q.mu.Unlock()
}

// TryPush adds a request and returns true, or returns false without adding if
// MaxDepth > 0 and the queue is at capacity. Used for new API requests.
func (q *Queue) TryPush(req types.InferenceRequest) bool {
	q.mu.Lock()
	if q.MaxDepth > 0 && len(q.items) >= q.MaxDepth {
		q.mu.Unlock()
		return false
	}
	q.pushLocked(req)
	q.cond.Signal()
	q.mu.Unlock()
	return true
}

// Len returns the number of items in the queue.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// canHandle reports whether a client with the given models and aliases can serve req.
// req.Model may be a canonical model name, an alias pointing to one or more targets,
// or the reserved pseudo-model "any" which matches any client with at least one model.
func canHandle(req *types.InferenceRequest, models map[string]bool, aliases map[string][]string) bool {
	if req.Model == "any" {
		for m := range models {
			if req.ModelAllowed(m) {
				return true
			}
		}
		return false
	}
	if models[req.Model] && req.ModelAllowed(req.Model) {
		return true
	}
	for _, target := range aliases[req.Model] {
		if models[target] && req.ModelAllowed(target) {
			return true
		}
	}
	return false
}

// PopBest removes and returns the highest-priority request whose model (or alias) is
// supported by the client described by models+aliases.
// Within the same priority tier, the oldest request (FIFO) is returned.
// Returns nil if no matching request exists.
func (q *Queue) PopBest(models map[string]bool, aliases map[string][]string) *types.InferenceRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.popBestLocked(models, aliases)
}

func (q *Queue) popBestLocked(models map[string]bool, aliases map[string][]string) *types.InferenceRequest {
	bestIdx := -1
	for i := range q.items {
		req := &q.items[i]
		if !canHandle(req, models, aliases) {
			continue
		}
		if bestIdx == -1 {
			bestIdx = i
			continue
		}
		best := &q.items[bestIdx]
		if req.Priority < best.Priority ||
			(req.Priority == best.Priority && req.EnqueuedAt.Before(best.EnqueuedAt)) {
			bestIdx = i
		}
	}
	if bestIdx == -1 {
		return nil
	}
	req := q.removeAt(bestIdx)
	return &req
}

// PeekBestForClient returns the best request (without removing it) for a client
// supporting the given models and aliases, preferring requests from preferOwner.
// Comparison order: affinity match > priority tier > FIFO.
//
// rank, when non-nil, is an extra hard filter: a request it rejects is
// skipped as if the client could not serve it. Everything that can rule out
// this client for a request belongs here rather than after selection, so that
// a request the client cannot take never shadows one it can. It is called with
// the queue locked and must not call back into the queue. For a request it
// accepts, it also gives a head start: how much earlier than it did the request
// counts as having arrived, which is never more than maxHeadStart. A request
// that could not win even with that is passed over without asking rank.
//
// held, when non-nil, is a last filter for what is costly to work out. It is
// asked only about a request that would otherwise be the choice so far, which
// in a long queue is a handful.
//
// Returns nil if no matching, eligible request exists.
func (q *Queue) PeekBestForClient(models map[string]bool, aliases map[string][]string, preferOwner string, maxHeadStart time.Duration, rank func(req *types.InferenceRequest) (headStart time.Duration, ok bool), held func(req *types.InferenceRequest) bool) *types.InferenceRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	bestIdx := -1
	var best types.Standing
	for i := range q.items {
		req := &q.items[i]
		at := types.StandingOf(req, preferOwner)
		if bestIdx != -1 && !at.Ahead(maxHeadStart).Before(best) {
			continue
		}
		if !canHandle(req, models, aliases) {
			continue
		}
		if rank != nil {
			headStart, ok := rank(req)
			if !ok {
				continue
			}
			at = at.Ahead(headStart)
		}
		if (bestIdx == -1 || at.Before(best)) && (held == nil || !held(req)) {
			bestIdx, best = i, at
		}
	}
	if bestIdx == -1 {
		return nil
	}
	cp := q.items[bestIdx]
	return &cp
}

// PopByID removes and returns the request with the given ID in O(1).
// Returns nil if not found (e.g. already consumed).
func (q *Queue) PopByID(id string) *types.InferenceRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	i, ok := q.byID[id]
	if !ok {
		return nil
	}
	req := q.removeAt(i)
	return &req
}

// Snapshot returns a copy of all queued requests in their current order.
func (q *Queue) Snapshot() []types.InferenceRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]types.InferenceRequest, len(q.items))
	copy(out, q.items)
	return out
}

// Drain removes and returns all queued requests, leaving the queue empty.
// Used during graceful shutdown to fail pending requests cleanly instead of
// leaving HTTP handlers hanging until the TTFT timeout fires.
func (q *Queue) Drain() []types.InferenceRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]types.InferenceRequest, len(q.items))
	copy(out, q.items)
	q.items = q.items[:0]
	for k := range q.byID {
		delete(q.byID, k)
	}
	return out
}

// Signal wakes up goroutines waiting on the queue (e.g., after a client becomes available).
func (q *Queue) Signal() {
	q.cond.Signal()
}
