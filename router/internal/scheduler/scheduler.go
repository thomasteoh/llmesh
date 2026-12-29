// router/internal/scheduler/scheduler.go
package scheduler

import (
	"log/slog"
	"sort"
	"sync"
	"time"

	"llmesh/pkg/types"
)

// AliasProvider supplies the current alias maps. Satisfied by *admin.State.
// Both views come from one cached snapshot, so they cannot disagree: AliasMap
// answers "can this client serve the request at all" for the queue, while
// AliasTargets carries the preference tiers the dispatch comparison needs.
type AliasProvider interface {
	AliasMap() map[string][]string
	AliasTargets() map[string][]types.AliasTarget
}

// OptProvider supplies request-optimization toggles. Satisfied by *admin.State.
type OptProvider interface {
	RequestOpts() types.RequestOptimization
}

// candidate is a (client, request) dispatch pairing under consideration.
type candidate struct {
	client types.ClientSummary
	// req is a copy, whose EnqueuedAt has had any head start applied.
	req types.InferenceRequest
	// warm is how many leading blocks of the prompt this client is thought to
	// hold for the resolved model; 0 when too few to matter.
	warm int
	// jobCost is how many prompt tokens of warmth one running job outweighs.
	// It keeps a system prompt that many conversations open with from piling
	// them all onto one client while others stand idle, and still returns a
	// long conversation to its own.
	jobCost int
	// resolved is the concrete model name this client would serve for req.Model,
	// chosen by placeOn from those the client can take the request on.
	resolved string
	// tier is the alias preference tier of resolved (0 for a concrete model or
	// "any"). Lower is preferred. Only comparable between candidates holding the
	// same request, since tiers of different aliases are unrelated numbers.
	tier int
}

// JobQueue is satisfied by *queue.Queue. Naming the three methods the dispatch
// loop uses lets a test stand in a queue that misbehaves — notably one whose
// selection and removal disagree, which is what the drain loop's termination
// guard exists to survive.
type JobQueue interface {
	PeekBestForClient(models map[string]bool, aliases map[string][]string, preferOwner string, maxHeadStart time.Duration, rank func(req *types.InferenceRequest) (headStart time.Duration, ok bool), held func(req *types.InferenceRequest) bool) *types.InferenceRequest
	PopByID(id string) *types.InferenceRequest
	Push(req types.InferenceRequest)
}

// Dispatcher is satisfied by *hub.Hub. It exposes only the methods the scheduler
// needs to dispatch jobs, so the scheduler package does not import hub.
type Dispatcher interface {
	AvailableClientList() []types.ClientSummary
	SendToClient(clientID string, msg any) bool
	IncrInFlight(clientID string)
	DecrInFlight(clientID string)
	TrackJob(clientID string, req types.InferenceRequest) bool
	// UntrackJob reports whether this caller held the record and removed it.
	UntrackJob(clientID, requestID string) bool
}

// Scheduler dispatches queued InferenceRequests to available hub clients.
type Scheduler struct {
	queue    JobQueue
	hub      Dispatcher
	aliases  AliasProvider
	opts     OptProvider
	pairing  PairingPolicy
	wanted   func(requestID string) bool
	refuse   func(req types.InferenceRequest) bool // see SetRefuse
	log      *slog.Logger
	signal   chan struct{}
	stopCh   chan struct{}
	once     sync.Once
	stopOnce sync.Once

	// warm is accessed only from the single dispatch-loop goroutine (and
	// synchronous drainQueue calls in tests), so it needs no lock.
	warm   warmIndex
	served servedStats
	// holdTimer wakes the loop when a held request's time is up.
	holdTimer *time.Timer
}

// New creates a Scheduler wired to the given queue, hub, and alias provider.
func New(q JobQueue, h Dispatcher, aliases AliasProvider, logger *slog.Logger) *Scheduler {
	s := &Scheduler{
		queue:   q,
		hub:     h,
		aliases: aliases,
		log:     logger,
		signal:  make(chan struct{}, 1),
		stopCh:  make(chan struct{}),
		warm:    warmIndex{},
		served:  servedStats{m: map[servedKey]served{}},
		pairing: ownerPairing{},
	}
	return s
}

// SetOptProvider registers the source of request-optimization toggles.
// Must be called before Start. Safe to leave unset (prefix affinity disabled).
func (s *Scheduler) SetOptProvider(p OptProvider) { s.opts = p }

// SetWanted registers how to tell whether a request's caller is still there.
// Must be called before Start. Unset, every request is taken to be wanted.
func (s *Scheduler) SetWanted(f func(requestID string) bool) { s.wanted = f }

// SetRefuse registers a last check on a request about to be given to a client,
// which has queued for as long as it took and may no longer be allowed to run.
// f returns true for one that is not, having told its caller.
// Must be called before Start.
func (s *Scheduler) SetRefuse(f func(req types.InferenceRequest) bool) { s.refuse = f }

// putBack returns a request that could not be handed over to the queue, as it
// was before it was given a model, so that it is not tied to the client that
// failed it. One whose caller left while it was out of the queue is dropped:
// the cancel found it neither queued nor running.
func (s *Scheduler) putBack(req types.InferenceRequest) {
	req.Model, req.WarmBlocks = req.RequestedModel, 0
	s.queue.Push(req)
	if s.wanted != nil && !s.wanted(req.ID) {
		s.queue.PopByID(req.ID)
	}
}

// Pairing is whether a requester may run on a client and on what terms.
type Pairing = types.Pairing

// PairingPolicy decides pairings; implementations must be cheap, since the
// scheduler asks once per requester per client per drain.
type PairingPolicy interface {
	Pair(reqOwner string, client types.ClientSummary) Pairing
}

// SetPairingPolicy installs access management's pairing decisions. Until
// one is installed, ownerPairing applies.
func (s *Scheduler) SetPairingPolicy(p PairingPolicy) { s.pairing = p }

// ownerPairing is the pairing without access management: anyone may use any
// client, its owner is the owner side, and the client's reserved slots are
// held back from everyone else.
type ownerPairing struct{}

func (ownerPairing) Pair(reqOwner string, c types.ClientSummary) Pairing {
	return Pairing{Allowed: true, OwnerSide: reqOwner == c.Owner, Reserved: c.OwnerSlots}
}

// jobRefLister is the optional hub method the pairing path uses to see who
// is already running on a client.
type jobRefLister interface {
	JobRefsOn(clientID string) []types.JobRef
}

// jobHolder is the optional hub method that tells whether a client still has a
// job it was given.
type jobHolder interface {
	HoldsJob(clientID, requestID string) bool
}

// Wake signals the scheduler to attempt dispatch. Safe to call from any goroutine.
func (s *Scheduler) Wake() {
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

// Start runs the dispatch loop in a background goroutine. Idempotent.
func (s *Scheduler) Start() {
	s.once.Do(func() {
		go s.loop()
	})
}

// Stop shuts down the scheduler. Safe to call multiple times.
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

// retryInterval is the scheduler's safety-net tick. The loop is otherwise
// edge-triggered, and a drain that abandons itself after re-queueing a request
// (client disconnected mid-dispatch, or its send buffer was momentarily full)
// leaves that request with no pending edge to wake it. On a small mesh whose
// only worker is part-way through a long generation, the next natural edge can
// be many minutes away — long enough for the request to expire at TTFT without
// ever having been offered to a client. Re-waking immediately instead would
// spin hot against a persistently full buffer.
const retryInterval = 5 * time.Second

func (s *Scheduler) loop() {
	ticker := time.NewTicker(retryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-s.signal:
			s.drainQueue()
		case <-ticker.C:
			s.drainQueue()
		}
	}
}

// drainQueue dispatches all currently dispatchable requests using client-centric
// scheduling: for each available client, find the best request for that client
// (owner > priority > FIFO, with a head start for a warm prompt), then pick the globally best (client, request)
// pair and dispatch.
// req.Model may be an alias; it is rewritten to the canonical model name before
// the job is sent to the client.
func (s *Scheduler) drainQueue() {
	aliases := s.aliases.AliasMap()
	aliasTargets := s.aliases.AliasTargets()

	var opts types.RequestOptimization
	if s.opts != nil {
		opts = s.opts.RequestOpts()
	}

	now := time.Now()
	fullHeadStart := time.Duration(opts.WarmHeadStartSeconds) * time.Second
	maxHold := time.Duration(opts.MaxWaitSeconds) * time.Second
	s.warm.expire(now)
	s.served.expire(now)

	// Snapshot the available clients once per drain. Copying each client's
	// Models/OwnerSlots/context maps is the expensive part, and none of those
	// change mid-drain — only in-flight counts do, and those we track locally
	// below. A concurrent job completion only frees slots, so a stale snapshot
	// is safe (at worst slightly conservative; the resulting OnAvailable wakes
	// the scheduler again).
	clients := s.hub.AvailableClientList()
	if len(clients) == 0 {
		return
	}

	// Local in-flight accounting layered on the snapshot so we don't re-list
	// (and re-copy maps) on every dispatch iteration.
	inFlight := make(map[string]int, len(clients))
	for _, c := range clients {
		inFlight[c.ID] = c.InFlight
	}
	// Access-managed pairing. pairMemo caches decisions for this drain;
	// running[clientID] is who is on each client, seeded from the hub and
	// extended as this drain dispatches.
	type ownerOn struct{ owner, client string }
	pairMemo := map[ownerOn]Pairing{}
	pair := func(reqOwner string, c types.ClientSummary) Pairing {
		k := ownerOn{reqOwner, c.ID}
		p, ok := pairMemo[k]
		if !ok {
			p = s.pairing.Pair(reqOwner, c)
			pairMemo[k] = p
		}
		return p
	}
	running := map[string][]types.JobRef{}
	runningOn := func(clientID string) []types.JobRef {
		refs, ok := running[clientID]
		if !ok {
			if l, can := s.hub.(jobRefLister); can {
				refs = l.JobRefsOn(clientID)
			}
			running[clientID] = refs
		}
		return refs
	}
	// ownerSideBusy reports whether owner-side work is running on c, which
	// is what an idle-only client waits for to end.
	ownerSideBusy := func(c types.ClientSummary) bool {
		// Requests to the worker's local API come from the machine itself,
		// which is the owner's side of it.
		if c.LocalBusy > 0 {
			return true
		}
		for _, j := range runningOn(c.ID) {
			if pair(j.Owner, c).OwnerSide {
				return true
			}
		}
		return false
	}

	elsewhere := map[string]bool{}
	runsElsewhere := func(req *types.InferenceRequest) bool {
		v, ok := elsewhere[req.ID]
		if !ok {
			v = s.CanRun(*req)
			elsewhere[req.ID] = v
		}
		return v
	}

	// warmOn is how much of req's prompt a client is thought to hold.
	warmOn := func(req *types.InferenceRequest, clientID, model string) int {
		if !opts.PrefixAffinity {
			return 0
		}
		return s.warm.atLeast(servedKey{clientID, model}, req.PrefixChain, minWarmBlocks)
	}

	// homes lists, once per request per drain, the clients that have proved to
	// keep prompts and hold enough of this one to be worth a wait, busy or not.
	homesOf := map[string][]warmHome{}
	var fleet []types.ClientSummary
	homes := func(req *types.InferenceRequest) []warmHome {
		if !opts.PrefixAffinity || !opts.PrefixWait || len(req.PrefixChain) < minHoldBlocks {
			return nil
		}
		hs, ok := homesOf[req.ID]
		if ok {
			return hs
		}
		if fleet == nil {
			fleet = s.fleet()
		}
		for _, c := range fleet {
			if m, tier, ok := s.couldRun(req, c, aliasTargets); ok {
				k := servedKey{c.ID, m}
				if n := s.warm.atLeast(k, req.PrefixChain, minHoldBlocks); n > 0 && s.served.get(k).hits >= 0.5 {
					hs = append(hs, warmHome{client: c.ID, blocks: n, tier: tier})
				}
			}
		}
		homesOf[req.ID] = hs
		return hs
	}
	// held reports whether req should be kept from a client for now, because
	// a busy one would answer it sooner.
	var release time.Time
	held := func(req *types.InferenceRequest, clientID, model string, tier int) bool {
		for _, h := range homes(req) {
			if h.client == clientID || h.tier > tier {
				continue
			}
			k := servedKey{clientID, model}
			until := req.EnqueuedAt.Add(holdFor(h.blocks-s.warm.matched(k, req.PrefixChain), s.served.get(k).rate, maxHold))
			if now.Before(until) {
				if release.IsZero() || until.Before(release) {
					release = until
				}
				return true
			}
		}
		return false
	}
	defer func() {
		if !release.IsZero() {
			s.wakeAt(release)
		}
	}()

	// lost leaves a client that would not take a job out of the rest of this
	// drain. The others are still served; ending the drain instead would let
	// one that has stopped reading hold up the whole mesh until it is dropped.
	lost := func(c types.ClientSummary) { inFlight[c.ID] = c.MaxConcurrent }

	// IDs selected for dispatch that the queue then refused to hand over. See
	// the PopByID failure below for why one repeat is fatal to the drain.
	var unpoppable map[string]bool

	for {
		var best *candidate
		for _, c := range clients {
			if inFlight[c.ID] >= c.MaxConcurrent {
				continue
			}
			// Everything that can rule this client out for a request is part of
			// the selection, never a check after it: a request the client cannot
			// take would otherwise shadow the ones it can and leave it idle.
			client := c
			place := func(req *types.InferenceRequest) (string, int, bool) {
				if req.TargetClient != "" && req.TargetClient != client.Token {
					return "", 0, false
				}
				p := pair(req.Owner, client)
				if !p.Allowed {
					return "", 0, false
				}
				if !p.OwnerSide {
					if p.IdleOnly && ownerSideBusy(client) {
						return "", 0, false
					}
					if p.PerRequesterMax > 0 {
						n := 0
						for _, j := range runningOn(client.ID) {
							if j.Owner == req.Owner {
								n++
							}
						}
						if n >= p.PerRequesterMax {
							return "", 0, false
						}
					}
				}
				allow := func(model string) bool {
					slots := client.SlotsFor(model)
					if slots < client.MaxConcurrent {
						n := 0
						for _, j := range runningOn(client.ID) {
							if j.Model == model {
								n++
							}
						}
						if n >= slots {
							return false
						}
					}
					// Slots the client keeps back from non-owner-side requesters.
					if p.OwnerSide {
						return true
					}
					reserved := p.ReservedFor(model)
					if reserved <= 0 {
						return true
					}
					others := 0
					for _, j := range runningOn(client.ID) {
						if j.Model == model && !pair(j.Owner, client).OwnerSide {
							others++
						}
					}
					return others < slots-reserved
				}
				m, tier, ok := placeOn(req, client, aliasTargets, func(model string) bool {
					return !client.Limited(model) && allow(model)
				})
				if ok || len(client.LimitedUntil) == 0 {
					return m, tier, ok
				}
				// Only rate-limited models here would do. Leave the request
				// for a client that is not limited, or if there is none, let
				// this one answer for itself.
				if m, tier, ok = placeOn(req, client, aliasTargets, allow); !ok || runsElsewhere(req) {
					return "", 0, false
				}
				return m, tier, true
			}
			req := s.queue.PeekBestForClient(c.Models, aliases, c.Owner, fullHeadStart, func(r *types.InferenceRequest) (time.Duration, bool) {
				m, _, ok := place(r)
				if !ok {
					return 0, false
				}
				return headStart(fullHeadStart, warmOn(r, client.ID, m), r.PrefixChain), true
			}, func(r *types.InferenceRequest) bool {
				// A request passed over here without being asked about is asked
				// before the drain ends, if this client still has room: the last
				// pass finds nothing to send, and so asks about them all.
				m, tier, _ := place(r)
				return held(r, client.ID, m, tier)
			})
			if req == nil {
				continue
			}
			resolved, tier, ok := place(req)
			if !ok {
				continue
			}
			// Compare using the locally-tracked in-flight count, not the
			// snapshot's stale value, so load-spreading stays accurate.
			cc := c
			cc.InFlight = inFlight[c.ID]
			cand := &candidate{client: cc, req: *req, warm: warmOn(req, c.ID, resolved), jobCost: opts.JobCostTokens, resolved: resolved, tier: tier}
			cand.req.EnqueuedAt = cand.req.EnqueuedAt.Add(-headStart(fullHeadStart, cand.warm, req.PrefixChain))
			if best == nil || betterCandidate(cand, best) {
				best = cand
			}
		}
		if best == nil {
			return // no dispatchable request
		}

		req := s.queue.PopByID(best.req.ID)
		if req == nil {
			// Normally this means the request was consumed concurrently (the
			// caller cancelled it, say). It is gone from the queue, so the next
			// iteration selects something else and the drain makes progress.
			//
			// If selection hands back the same ID a second time, though, the
			// queue is returning a request it cannot remove, and continuing
			// would spin this loop at full tilt on the single scheduler
			// goroutine — no request would ever dispatch again, and the burnt
			// CPU would slow the very inference workers we schedule onto.
			// Abandon the drain instead; the next wake starts clean.
			if unpoppable[best.req.ID] {
				s.log.Error("scheduler: queue returned a request it cannot remove, abandoning drain",
					"request_id", best.req.ID)
				return
			}
			if unpoppable == nil {
				unpoppable = make(map[string]bool)
			}
			unpoppable[best.req.ID] = true
			s.log.Debug("scheduler: request already consumed by another client", "request_id", best.req.ID)
			continue
		}

		if s.refuse != nil && s.refuse(*req) {
			s.log.Info("scheduler: request no longer allowed, dropped", "request_id", req.ID, "owner", req.Owner)
			continue
		}

		// Preserve the name the caller asked for before rewriting to the concrete
		// model, so a retry re-resolves the alias instead of being pinned to the
		// model that just failed. Idempotent: a released request arrives with
		// Model already restored to RequestedModel.
		if req.RequestedModel == "" {
			req.RequestedModel = req.Model
		}
		req.Model = best.resolved
		req.WarmBlocks = best.warm

		// Count the slot first, then track, then send. A client can answer faster
		// than this goroutine reaches the next line — a cache hit, or a shim fronting
		// an API that already has the response — so every step the completion path
		// undoes must already be in place before the job goes on the wire. Tracking
		// after sending leaves a window where the completion finds no job to untrack,
		// and its slot is never released nor its tokens and timings recorded;
		// incrementing after tracking leaves one where the reply's DecrInFlight
		// lands before this IncrInFlight and the count leaks the other way.
		s.hub.IncrInFlight(best.client.ID)
		if !s.hub.TrackJob(best.client.ID, *req) {
			s.hub.DecrInFlight(best.client.ID)
			s.putBack(*req)
			s.log.Warn("scheduler: client disconnected during dispatch, re-queued", "client_id", best.client.ID, "request_id", req.ID)
			lost(best.client)
			continue
		}
		// The caller may have left between the pop above and here, when its
		// cancel found the request neither queued nor running.
		if s.wanted != nil && !s.wanted(req.ID) {
			if s.hub.UntrackJob(best.client.ID, req.ID) {
				s.hub.DecrInFlight(best.client.ID)
			}
			continue
		}
		job := types.JobMsg{Type: "job", Request: req.ForWorker().ForModel(best.client.ModelNative[best.resolved])}
		if !s.hub.SendToClient(best.client.ID, job) {
			// The job never reached the client, so undo the tracking as well —
			// otherwise it lingers as a phantom in-flight job until its lease expires.
			//
			// Untracking also decides who re-queues. If the client died between
			// TrackJob and here, the hub's disconnect sweep has already taken
			// the record and released the request; untracking then finds
			// nothing, and pushing anyway would put a second copy of the same
			// ID in the queue behind the hub's.
			if !s.hub.UntrackJob(best.client.ID, req.ID) {
				s.log.Warn("scheduler: client unavailable, already re-queued by the hub", "client_id", best.client.ID, "request_id", req.ID)
				lost(best.client)
				continue
			}
			s.hub.DecrInFlight(best.client.ID)
			s.putBack(*req)
			s.log.Warn("scheduler: client unavailable, re-queued", "client_id", best.client.ID, "request_id", req.ID)
			lost(best.client)
			continue
		}

		// A cancel that came between tracking and sending overtook the job, and
		// the client ignored it. Repeat it, or the client would work for nobody
		// in a slot the router takes to be free. A request that timed out is
		// still wanted, to be tried again, so ask the hub as well; a job that
		// has finished already is not held either, and the cancel does nothing.
		h, can := s.hub.(jobHolder)
		if s.wanted != nil && !s.wanted(req.ID) || can && !h.HoldsJob(best.client.ID, req.ID) {
			s.hub.SendToClient(best.client.ID, types.CancelMsg{Type: "cancel", RequestID: req.ID})
		}

		if opts.PrefixAffinity {
			s.warm.record(servedKey{best.client.ID, best.resolved}, req.PrefixChain, now)
		}

		// Update local accounting so subsequent iterations see this dispatch.
		inFlight[best.client.ID]++
		running[best.client.ID] = append(runningOn(best.client.ID), types.JobRef{Owner: req.Owner, Model: req.Model})

		s.log.Info("scheduler: dispatched", "request_id", req.ID, "model", req.Model, "owner", req.Owner, "client_id", best.client.ID, "client_owner", best.client.Owner, "warm_blocks", best.warm, "prompt_blocks", len(req.PrefixChain))
	}
}

// fleetLister is the optional hub method listing busy clients too.
type fleetLister interface {
	Clients() []types.ClientSummary
}

// fleet lists every connected client, busy ones included where the hub can.
func (s *Scheduler) fleet() []types.ClientSummary {
	if l, ok := s.hub.(fleetLister); ok {
		return l.Clients()
	}
	return s.hub.AvailableClientList()
}

// CanRun reports whether some connected client could take req, now or once it
// has room, on a model whose backend is not limiting requests. Safe to call
// from any goroutine.
func (s *Scheduler) CanRun(req types.InferenceRequest) bool {
	aliases := s.aliases.AliasTargets()
	for _, c := range s.fleet() {
		if _, _, ok := s.couldRun(&req, c, aliases); ok {
			return true
		}
	}
	return false
}

// couldRun is where client would place req if it had room.
func (s *Scheduler) couldRun(req *types.InferenceRequest, c types.ClientSummary, aliases map[string][]types.AliasTarget) (string, int, bool) {
	if c.Draining || (req.TargetClient != "" && req.TargetClient != c.Token) {
		return "", 0, false
	}
	p := s.pairing.Pair(req.Owner, c)
	if !p.Allowed {
		return "", 0, false
	}
	return placeOn(req, c, aliases, func(model string) bool {
		return !c.Limited(model) && (p.OwnerSide || p.ReservedFor(model) < c.SlotsFor(model))
	})
}

// wakeAt makes the loop run again at t, replacing any earlier such request.
// Only the dispatch loop calls it.
func (s *Scheduler) wakeAt(t time.Time) {
	if s.holdTimer != nil {
		s.holdTimer.Stop()
	}
	s.holdTimer = time.AfterFunc(time.Until(t), s.Wake)
}

// betterCandidate reports whether candidate a should beat b. Ordering:
// for one request, alias preference tier > warmth against load; between
// requests, owner > priority > FIFO, counting a warm one's head start.
//
// Tier leads because it is an explicit operator statement about which model
// should serve the request, whereas warmth is only an
// optimisation — a conversation that spilled to a fallback tier should return to
// the preferred model as soon as it has capacity, even at the cost of a cold
// prefix. Tier is compared only between candidates holding the same request:
// applying it across requests would let a fallback-tier request jump the queue
// ahead of a higher-priority or older one.
func betterCandidate(a, b *candidate) bool {
	if a.req.ID == b.req.ID {
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.warm != b.warm {
			wa, wb := a.warm*tokensPerBlock-a.jobCost*a.client.InFlight, b.warm*tokensPerBlock-b.jobCost*b.client.InFlight
			if wa != wb {
				return wa > wb
			}
		}
	}
	return betterPair(a.client, a.req, b.client, b.req)
}

// betterPair reports whether (cA, reqA) is a better dispatch pair than (cB, reqB).
// Ordering: owner match > priority tier > FIFO > client load (betterClient).
// When both candidates hold the same request, client load decides immediately.
func betterPair(cA types.ClientSummary, reqA types.InferenceRequest, cB types.ClientSummary, reqB types.InferenceRequest) bool {
	// Same request competing across multiple clients: pure client quality comparison.
	if reqA.ID == reqB.ID {
		return betterClient(cA, cB)
	}
	aMatch := cA.Owner != "" && reqA.Owner == cA.Owner
	bMatch := cB.Owner != "" && reqB.Owner == cB.Owner
	if aMatch != bMatch || reqA.Priority != reqB.Priority {
		return types.BetterRequest(reqA, reqB, aMatch, bMatch)
	}
	if !reqA.EnqueuedAt.Equal(reqB.EnqueuedAt) {
		return reqA.EnqueuedAt.Before(reqB.EnqueuedAt)
	}
	return betterClient(cA, cB)
}

// betterClient reports whether client a is a better dispatch target than b.
// Ordering:
//  1. Unloaded (0 in-flight) before any loaded client — spreads work across machines.
//  2. Among equally unloaded: higher MaxConcurrent first (0/4 before 0/2).
//  3. Once all clients are loaded: more free slots first (2/4 before 1/2).
func betterClient(a, b types.ClientSummary) bool {
	aUnloaded := a.InFlight == 0
	bUnloaded := b.InFlight == 0
	if aUnloaded != bUnloaded {
		return aUnloaded
	}
	if a.InFlight == 0 {
		return a.MaxConcurrent > b.MaxConcurrent
	}
	return (a.MaxConcurrent - a.InFlight) > (b.MaxConcurrent - b.InFlight)
}

// fitsModel reports whether client can run req on model: its context window is
// large enough for the estimate, it is not known to lack an input modality the
// request carries (unknown capabilities pass), and it takes the caller's own
// format when the router could not convert the request.
func fitsModel(req *types.InferenceRequest, client types.ClientSummary, model string) bool {
	if ctx := client.ModelContextSizes[model]; ctx > 0 && req.ContextTokens > ctx {
		return false
	}
	if len(req.Modalities) > 0 && !types.ModalitiesCompatible(client.ModelModalities[model], req.Modalities) {
		return false
	}
	if req.Native != nil && req.Native.Required && !req.TakesNative(client.ModelNative[model]) {
		return false
	}
	return true
}

// placeOn picks the concrete model client would run req on, with that model's
// alias preference tier, or reports that there is none. Alias targets are tried
// in preference order and "any" in name order; the first that the caller may
// use, that fits the request, and that allow accepts wins. So a target that
// cannot take the request does not hide another on the same client that can.
func placeOn(req *types.InferenceRequest, client types.ClientSummary, aliases map[string][]types.AliasTarget, allow func(model string) bool) (string, int, bool) {
	ok := func(model string) bool {
		return client.Models[model] && req.ModelAllowed(model) && fitsModel(req, client, model) && allow(model)
	}
	if req.Model == "any" {
		names := make([]string, 0, len(client.Models))
		for m := range client.Models {
			names = append(names, m)
		}
		sort.Strings(names)
		for _, m := range names {
			if ok(m) {
				return m, 0, true
			}
		}
		return "", 0, false
	}
	for _, t := range aliases[req.Model] {
		if ok(t.Model) {
			return t.Model, t.Priority, true
		}
	}
	if ok(req.Model) {
		return req.Model, 0, true
	}
	return "", 0, false
}
