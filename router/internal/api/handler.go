package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"llmesh/pkg/types"
	"llmesh/router/internal/behaviour"
	"llmesh/router/internal/clientip"
	"llmesh/router/internal/dedup"
	"llmesh/router/internal/reqopt"
	"llmesh/router/internal/respcache"
	"llmesh/router/internal/translate"
)

var _apiLog atomic.Pointer[slog.Logger]

func init() {
	l := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	_apiLog.Store(l)
}

// SetLogger replaces the package logger atomically. Safe to call before ListenAndServe.
func SetLogger(l *slog.Logger) { _apiLog.Store(l) }

func apiLogger() *slog.Logger { return _apiLog.Load() }

// APIKeyStore is satisfied by *admin.State (duck typing — no import needed).
type APIKeyStore interface {
	ValidAPIKey(key string) bool
	PriorityFor(key string) types.Priority
	OwnerFor(key string) string
	LabelFor(key string) string
	KeyHash(key string) string
}

// AliasStore is satisfied by *admin.State (duck typing — no import needed).
type AliasStore interface {
	AliasMap() map[string][]string
}

// OptStore supplies the request-optimization toggles. Satisfied by *admin.State.
type OptStore interface {
	RequestOpts() types.RequestOptimization
}

// StatsRecorder is satisfied by *stats.Stats (duck typing — no import needed).
type StatsRecorder interface {
	Record(model, user string, prompt, completion int)
}

// UsageRecorder persists per-request usage for time-series reporting.
// Satisfied by *admin.UsageRecorder (duck typing — no import needed).
type UsageRecorder interface {
	// cached is the part of prompt served from a prompt cache.
	RecordUsage(model, owner, keyLabel string, prompt, cached, completion int)
}

// Canceller is satisfied by *hub.Hub (duck typing — no import needed).
// CancelRequest broadcasts a cancel to the client holding the given requestID.
type Canceller interface {
	CancelRequest(requestID string)
	// TimeoutRequest does the same for one given up on, not one given up.
	TimeoutRequest(requestID string)
}

// ModelAuthorizer decides which models an API key may use. Satisfied by
// *admin.State. It returns the subset of candidates permitted at endpoint and,
// when none are, a reason fit for the caller.
type ModelAuthorizer interface {
	//
	// asked is the name the request used. A key scoped to an alias by name may
	// use the alias's targets through it, and only through it.
	AuthorizeModels(key, endpoint, sourceIP, asked string, candidates []string, attrs map[string]map[string]any) ([]string, string)
	// ScopeAliases lists the aliases a key is scoped to by name.
	ScopeAliases(key string) []string
}

// ModelAttrSource describes a model for access policies. *hub.Hub supplies
// what the fleet reports (context size, modalities, serving kind) and
// *admin.State what is configured (pricing basis).
type ModelAttrSource interface {
	ModelAttrs(model string) map[string]any
}

// LimitProvider is satisfied by *admin.State (duck typing — no import needed).
// MaxConcurrentFor returns the max concurrent limit for a key (0 = unlimited).
type LimitProvider interface {
	MaxConcurrentFor(key string) int
}

// BudgetChecker narrows the models a request may use to those its key's budget
// still allows. When it leaves any out, reason says why, in words fit for the
// caller, and resets is when that ends, zero if it does not end by itself.
// Satisfied by *admin.State.
type BudgetChecker interface {
	WithinBudget(key string, models []string) (allowed []string, reason string, resets time.Time, err error)
}

// Enqueuer accepts new inference requests. Satisfied by *queue.Queue.
type Enqueuer interface {
	TryPush(req types.InferenceRequest) bool
	Push(req types.InferenceRequest)
	PopByID(id string) *types.InferenceRequest
	Len() int
}

// ResponseStore routes response chunks to HTTP handlers. Satisfied by *correlation.Store.
type ResponseStore interface {
	Create(requestID string) <-chan *types.ChunkMsg
	Delete(requestID string)
}

// Waker triggers the dispatch scheduler. Satisfied by *scheduler.Scheduler.
type Waker interface {
	Wake()
}

type Handler struct {
	Keys        APIKeyStore
	Fleet       FleetSource   // connected clients; nil = none
	Pairing     PairingPolicy // optional; nil = every client serves everyone
	Aliases     AliasStore
	Rules       AliasRules // optional; nil = aliases only choose models
	Opts        OptStore   // optional; nil = no request optimization
	Stats       StatsRecorder
	Usage       UsageRecorder
	Queue       Enqueuer
	Correlation ResponseStore
	Scheduler   Waker
	Canceller   Canceller     // optional; nil = no cancellation
	Limits      LimitProvider // optional; nil = no per-key concurrency limits
	// Access decides model access per key; nil admits every model (tests and
	// callers that predate access management).
	Access ModelAuthorizer
	// Budgets refuses requests from keys that have used up their budget; nil =
	// no budgets.
	Budgets BudgetChecker
	// ModelAttrs are merged, in order, into the attributes policies see for
	// each candidate model.
	ModelAttrs []ModelAttrSource
	// ProxyHops is how many trusted proxies add to X-Forwarded-For, for
	// deciding the caller's address in access policies. 0 trusts none.
	ProxyHops int
	Dedup     *dedup.Registry  // optional; nil = no coalescing
	Cache     *respcache.Cache // optional; nil = no response cache
	// MaxRequestBytes caps the inbound request body size. 0 = default (8 MiB);
	// values above the 15 MiB ceiling are clamped so a body that clears ingress
	// still fits the client WebSocket frame limit once wrapped in a job.
	MaxRequestBytes   int
	TTFTTimeout       time.Duration
	ActivityTimeout   time.Duration
	BatchTimeout      time.Duration
	KeepAliveInterval time.Duration
	active            keyCounter
	requestCount      atomic.Int64
	oversizeCount     atomic.Int64 // requests rejected for exceeding MaxRequestBytes
	contextSample     contextSample
	multimodalCount   atomic.Int64 // requests carrying non-text input modalities
}

const (
	defaultMaxRequestBytes = 8 << 20 // 8 MiB — comfortably fits typical base64 images
	// maxRequestBytesCeiling keeps the configurable limit below the 16 MiB
	// WebSocket frame cap (hub.maxReadBytes) so a body that clears ingress still
	// fits the client's read limit once wrapped in a JobMsg envelope.
	maxRequestBytesCeiling = 15 << 20 // 15 MiB
)

func (h *Handler) maxRequestBytes() int64 {
	n := h.MaxRequestBytes
	if n <= 0 {
		n = defaultMaxRequestBytes
	}
	if n > maxRequestBytesCeiling {
		n = maxRequestBytesCeiling
	}
	return int64(n)
}

// RejectedTooLarge returns the number of requests rejected for exceeding the
// body-size limit since startup.
func (h *Handler) RejectedTooLarge() int64 { return h.oversizeCount.Load() }

// MultimodalRequests returns the number of accepted requests carrying non-text
// input modalities (images/audio) since startup.
func (h *Handler) MultimodalRequests() int64 { return h.multimodalCount.Load() }

func (h *Handler) ttftTimeout() time.Duration {
	if h.TTFTTimeout > 0 {
		return h.TTFTTimeout
	}
	return 15 * time.Minute
}

func (h *Handler) activityTimeout() time.Duration {
	if h.ActivityTimeout > 0 {
		return h.ActivityTimeout
	}
	return 5 * time.Minute
}

func (h *Handler) batchTimeout() time.Duration {
	if h.BatchTimeout > 0 {
		return h.BatchTimeout
	}
	return 60 * time.Minute
}

func (h *Handler) keepAliveInterval() time.Duration {
	if h.KeepAliveInterval > 0 {
		return h.KeepAliveInterval
	}
	return 15 * time.Second
}

// Count returns the total number of API requests handled since startup.
func (h *Handler) Count() int64 {
	return h.requestCount.Load()
}

// cancelRequest removes a request from the queue (if not yet dispatched) and
// sends a cancel message to the client (if already dispatched). Both are no-ops
// if the request has already completed.
//
// Its answer channel goes first. A request on its way between the queue and a
// client is in neither, so the cancel misses it; whoever is moving it looks for
// the channel once it has arrived, and drops it if there is none.
func (h *Handler) cancelRequest(reqID string) {
	h.Correlation.Delete(reqID)
	h.Queue.PopByID(reqID) // no-op if already dispatched
	if h.Canceller != nil {
		h.Canceller.CancelRequest(reqID)
	}
}

// giveUp is timeoutRequest when the caller is told so rather than the request
// queued again. The channel goes first, as in cancelRequest.
func (h *Handler) giveUp(reqID string) {
	h.Correlation.Delete(reqID)
	h.timeoutRequest(reqID)
}

// timeoutRequest stops the current attempt at a request whose worker ran out of
// time. The caller may queue it again, so its answer channel stays.
func (h *Handler) timeoutRequest(reqID string) {
	h.Queue.PopByID(reqID)
	if h.Canceller != nil {
		h.Canceller.TimeoutRequest(reqID)
	}
}

// attributedModel returns the model a completed request is attributed to, for
// both accounting and the completion log.
//
// served is the concrete name the hub stamped on the response chunks, and is
// the only authority: it is the model the scheduler actually dispatched to,
// after alias resolution, tier fallback, and any retries. It is empty only when
// no chunk carried one — a timeout, a shutdown drain, a terminal error chunk the
// router synthesised for itself, or a chunk from a client that no longer holds
// the job.
//
// There is deliberately no fallback that resolves an alias to one of its
// targets. Guessing that way is what misattributed alias usage in the first
// place, and keeping the guess on the rare path would only make the same error
// rarer without making it visible. Attributing to the name the caller used
// instead leaves the tokens and request counted, prices them at zero (no
// pricing row matches an alias), and surfaces them in unpriced_requests, where
// a request nobody could attribute shows up as one.
//
// Takes no handler state on purpose: attribution consults nothing it could
// disagree with.
func attributedModel(req *types.InferenceRequest, served string) string {
	if served != "" {
		return served
	}
	return req.Model
}

// recordStats records token usage for a completed request against the model
// that actually served it. See attributedModel for how that is determined.
func (h *Handler) recordStats(req *types.InferenceRequest, usage *types.UsageInfo, served string) {
	if usage == nil {
		return
	}
	model := attributedModel(req, served)
	prompt, completion := usage.PromptTokens, usage.CompletionTokens
	if req.Coalesced {
		// The run's tokens are counted once, by the request that caused it.
		prompt, completion = 0, 0
	}
	if h.Stats != nil {
		h.Stats.Record(model, req.Owner, prompt, completion)
	}
	if h.Usage != nil {
		h.Usage.RecordUsage(model, req.Owner, req.APIKeyLabel, prompt, usage.CacheReadTokens, completion)
	}
}

// recordDone counts a completed answer by its final chunk, or by estimate when
// the backend did not say what it used.
func (h *Handler) recordDone(req *types.InferenceRequest, final types.ChunkMsg, partial partialAnswer) {
	if final.Usage == nil && final.Error == "" {
		h.recordPartial(req, partial)
		return
	}
	h.recordStats(req, final.Usage, partial.model)
}

func (h *Handler) enqueue(
	w http.ResponseWriter,
	r *http.Request,
	inbound func([]byte) (*types.InferenceRequest, error),
) {
	key := ExtractAPIKey(r)
	if key == "" || !h.Keys.ValidAPIKey(key) {
		apiLogger().Error("api: unauthorized", "ip", h.policyIP(r), "key_prefix", maskKey(key), "path", r.URL.Path)
		unauthorised(w)
		return
	}

	// Per-key concurrency limit: turn a key at its limit away before reading
	// the body. The slot itself is taken once the request is known to be good.
	owner, label, limit := h.Keys.OwnerFor(key), h.Keys.LabelFor(key), 0
	if h.Limits != nil {
		limit = h.Limits.MaxConcurrentFor(key)
	}
	if limit > 0 && h.active.count(label) >= limit {
		h.keyLimitReached(w, r, label, limit)
		return
	}

	// MaxBytesReader (not LimitReader) so an over-limit body is rejected with a
	// clear 413 rather than silently truncated into invalid or partial JSON.
	r.Body = http.MaxBytesReader(w, r.Body, h.maxRequestBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			h.oversizeCount.Add(1)
			apiLogger().Warn("api: request body too large", "limit_bytes", h.maxRequestBytes(), "ip", h.policyIP(r))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			w.Write([]byte(`{"error":{"message":"request body too large","type":"invalid_request_error"}}` + "\n"))
			return
		}
		apiLogger().Warn("api: read body failed", "error", err, "ip", h.policyIP(r))
		internalError(w)
		return
	}

	req, err := inbound(body)
	if err != nil {
		apiLogger().Warn("api: bad request", "error", err, "model", sanitizeModel(req), "ip", h.policyIP(r))
		b, _ := json.Marshal(err.Error())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":{"message":%s,"type":"invalid_request_error"}}`+"\n", b)
		return
	}

	// Request optimization: shape the request before any downstream work
	// (word count, hashing, dispatch) so all of it sees the cleaned form.
	var opts types.RequestOptimization
	if h.Opts != nil {
		opts = h.Opts.RequestOpts()
		reqopt.Clean(req, opts)
	}

	var aliases map[string][]string
	if h.Aliases != nil {
		aliases = h.Aliases.AliasMap()
	}

	// The request can run on whichever of these models the key may use and a
	// client that takes its owner's work is serving. Everything below is judged
	// against that set, so nothing is accepted that could only ever wait.
	fl := h.fleetFor(owner)
	model, fl, target, err := fl.target(req.Model, aliases)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	req.TargetClient = target
	candidates := fl.candidates(model, aliases)
	if !fl.serves(candidates) {
		apiLogger().Warn("api: no worker for model", "model", req.Model, "owner", owner, "ip", h.policyIP(r))
		writeError(w, http.StatusServiceUnavailable, "server_error", "", fmt.Sprintf("no worker available for model %q — none that serves it is online and open to you", req.Model))
		return
	}

	// Access: the models this key may reach. An alias or "any" is admitted if
	// any candidate is permitted, and the request carries the permitted set
	// so dispatch never resolves it to one that is not.
	if h.Access != nil {
		allowed, reason := h.Access.AuthorizeModels(key, r.URL.Path, h.policyIP(r), model, candidates, h.modelAttrs(candidates))
		if len(allowed) == 0 {
			apiLogger().Warn("api: model access denied", "model", req.Model, "key", maskKey(key), "reason", reason, "ip", h.policyIP(r))
			writeError(w, http.StatusForbidden, "permission_error", "", fmt.Sprintf("access to model %q denied: %s", req.Model, reason))
			return
		}
		req.AllowedModels = allowed
		candidates = allowed
		if !fl.serves(candidates) {
			writeError(w, http.StatusServiceUnavailable, "server_error", "", fmt.Sprintf("no worker available for model %q — the targets you may use are offline", req.Model))
			return
		}
	}

	// Budget: like access, it narrows what the request may run on, so an alias
	// whose paid targets are over budget still reaches its free ones. Only
	// admission is checked, not a request already accepted.
	if h.Budgets != nil {
		allowed, reason, resets, err := h.Budgets.WithinBudget(key, candidates)
		if err != nil {
			apiLogger().Error("api: budget check failed", "error", err, "key", maskKey(key))
			serviceUnavailable(w, "budget could not be checked, try again")
			return
		}
		if len(allowed) < len(candidates) {
			if !fl.serves(allowed) {
				apiLogger().Warn("api: over budget", "model", req.Model, "key", maskKey(key), "reason", reason, "ip", h.policyIP(r))
				overBudget(w, reason, resets)
				return
			}
			req.AllowedModels = allowed
			candidates = allowed
		}
	}

	// What the alias does to its requests, before anything measures, compares
	// or sends the prompt.
	rules, err := h.rulesFor(model)
	if err != nil {
		apiLogger().Error("api: alias behaviour could not be read", "error", err, "model", req.Model)
		serviceUnavailable(w, fmt.Sprintf("model %q is not set up correctly; ask whoever runs this router", req.Model))
		return
	}
	if err := rules.Apply(req); err != nil {
		badRequest(w, err.Error())
		return
	}

	// A request with the caller's own body attached goes natively only to a
	// worker that takes that format. With none connected, one the router
	// could convert runs converted and drops the body; one it could not is
	// refused here with what it could not convert.
	if req.Native != nil && !fl.takesNative(candidates, req.Native.Format) {
		if req.Native.Required {
			apiLogger().Warn("api: request needs a native worker", "model", req.Model, "reason", req.Native.Reason, "ip", h.policyIP(r))
			badRequest(w, req.Native.Reason+" (no worker for this model takes "+req.Native.Format+" requests as sent)")
			return
		}
		req.Native = nil
	}

	// Analyse message content once: approximate prompt word count (used for the
	// context check) and the non-text input modalities the request carries
	// (used for capability routing).
	req.WordCount, req.Modalities = analyzeMessages(req)
	if len(req.Modalities) > 0 {
		h.multimodalCount.Add(1)
		if !fl.takesInput(candidates, req.Modalities) {
			apiLogger().Warn("api: model does not support required input modalities",
				"model", req.Model, "modalities", req.Modalities, "ip", h.policyIP(r))
			writeError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_modality", fmt.Sprintf("model %q does not support %v input", req.Model, req.Modalities))
			return
		}
	}

	// Refuse a prompt too long for every client that could take it. If only
	// some are too small, the scheduler waits for one that is not.
	// The answer's length limit is a ceiling, not a need: backends stop at the
	// end of the window. So it steers the request to a client with room for
	// both where there is one, and never rules out the largest.
	if req.WordCount > 0 {
		largest, unknown := fl.contextLimit(candidates)
		h.trimContext(req, opts, largest)
		prompt := types.EstimateTokens(req.WordCount, 0)
		if largest > 0 && prompt > largest && !unknown {
			apiLogger().Warn("api: context too large for model",
				"model", req.Model, "estimated_tokens", prompt, "max_context", largest, "ip", h.policyIP(r))
			writeError(w, http.StatusBadRequest, "context_length_exceeded", "context_length_exceeded", fmt.Sprintf(
				"estimated prompt length (%d tokens) exceeds the maximum context size (%d) for model %q", prompt, largest, req.Model))
			return
		}
		req.ContextTokens = prompt + req.MaxTokens
		if largest > 0 {
			req.ContextTokens = max(prompt, min(req.ContextTokens, largest))
		}
	}

	req.ID = uuid.New().String()
	req.Owner = owner
	req.APIKeyLabel = label
	req.KeyHash = h.Keys.KeyHash(key)
	req.Priority = h.Keys.PriorityFor(key)

	// The key's slot is held from here until the answer is done, queueing
	// included, so requests cannot pile up in the queue and all run at once.
	release, ok := h.active.acquire(label, limit)
	if !ok {
		h.keyLimitReached(w, r, label, limit)
		return
	}
	// detached is set when a background pump takes over the request, and with
	// it the cleanup deferred here.
	detached := false
	defer func() {
		if !detached {
			release()
		}
	}()
	h.requestCount.Add(1)
	req.EnqueuedAt = time.Now()

	// Answers are kept per user, and only repeated for a request that may use
	// the same models by the same names.
	scope := owner + "|" + strings.Join(req.AllowedModels, ",")
	if rules.Checks() {
		scope += "|checked"
	}
	var plan cachePlan
	cacheKey := ""
	if h.Cache != nil {
		if plan = planCache(r, req, opts); plan.store {
			cacheKey = dedup.ContentHashScoped(req, false, scope+"|"+strings.Join(aliases[model], ","))
			if plan.maxAge > 0 {
				if chunks, age, ok := h.Cache.Get(cacheKey, plan.maxAge); ok {
					req.Coalesced = true // its tokens were counted the first time
					apiLogger().Info("api: answered from the response cache", "request_id", req.ID, "model", req.Model, "owner", req.Owner, "key_label", req.APIKeyLabel, "age", age.Round(time.Second).String())
					w.Header().Set("X-Cache", "HIT")
					w.Header().Set("Age", strconv.Itoa(int(age.Seconds())))
					h.respond(w, r, req, dedup.MakeSubscriberChan(r.Context(), chunks, nil), nil, nil)
					return
				}
			}
		}
	}

	// Coalescing: if an identical request is already in flight, subscribe to its
	// response instead of occupying a new worker slot. Only requests made with
	// the same owner and the same permitted models join, so a follower never
	// receives output produced under permissions it does not hold.
	hash := ""
	if h.Dedup != nil && opts.Coalesce {
		hash = dedup.ContentHashScoped(req, opts.CoalesceNormalize, scope)
		role, buf, live := h.Dedup.RegisterOrSubscribe(hash)
		switch role {
		case dedup.RoleFollower:
			req.Coalesced = true
			apiLogger().Info("api: request coalesced", "request_id", req.ID, "model", req.Model, "owner", req.Owner, "key_label", req.APIKeyLabel, "ip", h.policyIP(r))
			defer h.Dedup.Unsubscribe(hash, live)
			h.respond(w, r, req, dedup.MakeSubscriberChan(r.Context(), buf, live), nil, nil)
			return
		case dedup.RoleOriginal:
			// Unregistered when done, however that comes about.
			defer func() {
				if !detached && hash != "" {
					h.Dedup.Unregister(hash)
				}
			}()
		case dedup.RoleIndependent:
			// An identical request is in flight but has produced too much
			// output to replay from the start. This caller owns no registry
			// entry, so it must neither forward nor unregister.
			apiLogger().Debug("api: coalescing unavailable, running independently", "model", req.Model)
			hash = ""
		}
	}

	ch := h.Correlation.Create(req.ID)
	defer func() {
		if !detached {
			h.Correlation.Delete(req.ID)
		}
	}()

	// The queue gets the bare model name to resolve; req keeps the name the
	// caller used, which the answer repeats.
	queued := *req
	queued.Model = model
	if opts.PrefixAffinity {
		queued.PrefixChain = reqopt.PrefixChain(req)
	}
	if !h.Queue.TryPush(queued) {
		apiLogger().Warn("api: queue full, rejecting request", "request_id", req.ID, "model", req.Model, "owner", req.Owner, "queue_depth", h.Queue.Len())
		writeError(w, http.StatusTooManyRequests, "server_error", "", "server busy, queue is full — try again shortly")
		return
	}
	apiLogger().Info("api: request enqueued", "request_id", req.ID, "model", req.Model, "owner", req.Owner, "key_label", req.APIKeyLabel, "priority", priorityName(int(req.Priority)), "stream", req.Stream, "word_count", req.WordCount, "ip", h.policyIP(r), "queue_depth", h.Queue.Len())
	h.Scheduler.Wake()

	// This caller going away must not cancel an answer other callers were
	// coalesced onto. When followers remain, a pump takes over the stream, and
	// this handler leaves the request and its cleanup to it.
	also := &tap{dedup: h.Dedup, hash: hash}
	also.again = func() {
		queued.Attempts = req.Attempts
		h.Queue.Push(queued)
		h.Scheduler.Wake()
	}
	if rules.Checks() {
		also.check = &checker{h: h, req: req, rules: rules, messages: req.Messages,
			push: func(messages []types.Message, models []string) {
				queued.ID, queued.Messages, queued.EnqueuedAt = req.ID, messages, time.Now()
				if models != nil {
					queued.AllowedModels = models
				}
				also.again()
			},
			others: func(served string) []string { return h.otherModels(req, candidates, served) },
		}
	}
	if plan.store {
		also.rec = h.Cache.Record(cacheKey)
		w.Header().Set("X-Cache", "MISS")
	}
	var onDisconnect func(partialAnswer) bool
	if hash != "" {
		onDisconnect = func(partial partialAnswer) bool {
			if h.Dedup.UnregisterIdle(hash) {
				hash = "" // no longer this request's to unregister
				return false
			}
			detached = true
			go func() {
				defer release()
				h.pumpForFollowers(req, also, ch, partial)
			}()
			return true
		}
	}
	h.respond(w, r, req, ch, also, onDisconnect)
}

// respond writes the answer arriving on ch in the form the caller asked for.
func (h *Handler) respond(w http.ResponseWriter, r *http.Request, req *types.InferenceRequest, ch <-chan *types.ChunkMsg, also *tap, onDisconnect func(partialAnswer) bool) {
	if req.Stream {
		h.streamResponse(w, r, req, ch, also, onDisconnect)
	} else {
		h.batchResponse(w, r, req, ch, also, onDisconnect)
	}
}

func (h *Handler) keyLimitReached(w http.ResponseWriter, r *http.Request, label string, limit int) {
	apiLogger().Warn("api: per-key concurrency limit reached", "key", label, "limit", limit, "ip", h.policyIP(r))
	writeError(w, http.StatusTooManyRequests, "rate_limit_error", "", "concurrency limit reached for your API key — try again shortly")
}

// overBudget refuses a request the way OpenAI refuses one over its quota.
func overBudget(w http.ResponseWriter, reason string, resets time.Time) {
	if !resets.IsZero() {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(time.Until(resets).Seconds())))))
	}
	writeError(w, http.StatusTooManyRequests, "insufficient_quota", "insufficient_quota", "request refused: "+reason)
}

// partialAnswer estimates what a request used when no usage report says: the
// caller left before the end, or the backend sent none. Without it, closing the
// connection just before the last chunk would leave an answer uncounted, and a
// budget unspent.
type partialAnswer struct {
	begun bool
	bytes int
	model string // the concrete model, as attributedModel wants it
}

func (p *partialAnswer) add(c types.ChunkMsg) {
	p.begun = true
	n := len(c.Delta) + len(c.ReasoningDelta) + len(c.ToolCallsDelta)
	if n == 0 {
		n = len(c.NativeBody)
	}
	p.bytes += n
	if c.Model != "" {
		p.model = c.Model
	}
}

// recordPartial counts what a request that ended early had used by then. One no
// worker had begun to answer used nothing.
func (h *Handler) recordPartial(req *types.InferenceRequest, p partialAnswer) {
	if !p.begun || req.Coalesced {
		return
	}
	usage := &types.UsageInfo{
		PromptTokens:     types.EstimateTokens(req.WordCount, 0),
		CompletionTokens: (p.bytes + 3) / 4, // about 4 bytes to a token
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	h.recordStats(req, usage, p.model)
}

// emptyChunk reports whether c only says that the worker is alive.
func emptyChunk(c types.ChunkMsg) bool {
	return !c.Done && c.Delta == "" && c.ReasoningDelta == "" && len(c.ToolCallsDelta) == 0 && c.Native == "" && len(c.NativeBody) == 0
}

// recordAbandoned counts a request whose caller has gone, including the chunks
// that had arrived but not been read, the last one among them if it had.
func (h *Handler) recordAbandoned(req *types.InferenceRequest, p partialAnswer, ch <-chan *types.ChunkMsg) {
	for {
		select {
		case got, open := <-ch:
			var chunk types.ChunkMsg
			if open {
				chunk = *got
			}
			if !open {
				h.recordPartial(req, p)
				return
			}
			if !chunk.Requeued {
				p.add(chunk)
			}
			if chunk.Done {
				h.recordDone(req, chunk, p)
				return
			}
		default:
			h.recordPartial(req, p)
			return
		}
	}
}

// pumpForFollowers finishes a coalesced request whose original caller has gone
// away, forwarding the remaining chunks to the followers still waiting on it.
// It owns the request's correlation entry and hash's registry entry from the moment
// it starts, and releases both on return.
//
// Without it, one caller closing its connection would cancel the inference and
// close every follower's channel without a terminal chunk, so all of them would
// report a failure for work that was progressing normally.
func (h *Handler) pumpForFollowers(req *types.InferenceRequest, also *tap, ch <-chan *types.ChunkMsg, partial partialAnswer) {
	hash := also.hash
	left := h.Dedup.Left(hash)
	defer func() {
		if hash != "" {
			h.Dedup.Unregister(hash)
		}
	}()
	defer func() { h.Correlation.Delete(req.ID) }() // the ID may change

	// The followers' own handlers count no tokens, so this has to. partial
	// starts with what the original caller had received.
	activity := h.activityTimeout()
	limit := activity
	if !partial.begun {
		limit = h.ttftTimeout() // it may still be queued
	}
	idle := time.NewTimer(limit)
	defer idle.Stop()

	apiLogger().Info("api: original disconnected, finishing for coalesced followers", "request_id", req.ID)

	for {
		select {
		case got, open := <-ch:
			var chunk types.ChunkMsg
			if open {
				chunk = *got
			}
			if !open {
				// Unregister closes the followers without a terminal chunk, so
				// they report the truncation rather than a silent short answer.
				apiLogger().Warn("api: coalesced stream ended without completion", "request_id", req.ID)
				return
			}
			raw := chunk
			chunk, next := also.receive(raw)
			if next != nil {
				ch, partial = next, partialAnswer{} // counted already
			}
			also.forward(chunk)
			if !chunk.Requeued {
				partial.add(raw)
			}
			if chunk.Done {
				h.recordDone(req, chunk, partial)
				return
			}
			limit = activity
			if chunk.Requeued {
				limit = h.ttftTimeout()
			}
			idle.Reset(limit)
		case <-left:
			// Every follower may leave too; there is then nobody left to
			// finish for, and the worker should stop.
			if h.Dedup.UnregisterIdle(hash) {
				hash = ""
				apiLogger().Info("api: all coalesced followers gone, cancelling", "request_id", req.ID)
				h.cancelRequest(req.ID)
				h.recordAbandoned(req, partial, ch)
				return
			}
		case <-idle.C:
			apiLogger().Warn("api: coalesced worker silent, cancelling", "request_id", req.ID, "timeout", limit.String())
			h.giveUp(req.ID)
			return
		}
	}
}

// onDisconnect, when non-nil, is called if the caller's connection drops while
// the response is still in flight. Returning true means ownership of ch has
// passed to a background pump, so this handler must not cancel the request.
func (h *Handler) streamResponse(w http.ResponseWriter, r *http.Request, req *types.InferenceRequest, ch <-chan *types.ChunkMsg, also *tap, onDisconnect func(partialAnswer) bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		internalError(w)
		return
	}

	tracked := &writeTracker{ResponseWriter: w}
	w = tracked

	ttft := h.ttftTimeout()
	activity := h.activityTimeout()

	// Anthropic streaming uses a stateful encoder to emit the required named
	// event lifecycle (message_start → content_block_* → message_delta → stop).
	// The Responses API likewise needs its item and event sequence tracked.
	var anthropicStreamer *translate.AnthropicStreamer
	var responsesStreamer *translate.ResponsesStreamer
	switch req.SourceFmt {
	case "anthropic":
		anthropicStreamer = translate.NewAnthropicStreamer(req.ID, req.Model)
	case "openai-responses":
		responsesStreamer = translate.NewResponsesStreamer(req.ID, req.Model)
	}
	openAIStreamer := translate.NewOpenAIStreamer(req.ID, req.Model)
	nativeStream := false
	streamError := func(message string) {
		h.writeStreamError(w, flusher, req, responsesStreamer, message, http.StatusInternalServerError)
	}

	// Phase 1 — queue + TTFT timer: covers queue wait, prompt evaluation, and
	// time-to-first-token. Generous because large-context prompt eval on slow
	// local hardware can take many minutes before producing the first output token.
	queueTimer := time.NewTimer(ttft)
	defer queueTimer.Stop()

	// Phase 2 — activity timer: resets on every chunk. Fires only if the worker
	// goes silent, indicating a crash or stuck inference.
	activityTimer := time.NewTimer(activity)
	activityTimer.Stop() // activated when first chunk arrives
	defer activityTimer.Stop()

	resetActivity := func() {
		if !activityTimer.Stop() {
			select {
			case <-activityTimer.C:
			default:
			}
		}
		activityTimer.Reset(activity)
	}

	// SSE keep-alive: send a comment line periodically while waiting for first chunk.
	// Prevents HTTP clients from treating an idle connection as timed out.
	keepAlive := time.NewTicker(h.keepAliveInterval())
	defer keepAlive.Stop()

	started := false
	var firstTokenAt time.Time
	// The concrete model behind req.Model, learned from the chunks themselves.
	// Last one wins: a mid-stream retry re-resolves the alias, and the model
	// that finished the response is the one the tokens should be billed to.
	var servedModel string
	var partial partialAnswer

	for {
		select {
		case got, open := <-ch:
			var chunk types.ChunkMsg
			if open {
				chunk = *got
			}
			if !open {
				// The channel closed without a Done chunk: abnormal termination
				// (cancellation, correlation dropped, or a coalesced original
				// that ended without completing). Emit a terminal error rather
				// than letting the stream stop silently mid-response.
				apiLogger().Warn("api: stream ended without completion", "request_id", req.ID)
				streamError("response ended unexpectedly")
				return
			}
			raw := chunk
			chunk, next := also.receive(raw)
			if next != nil {
				ch, partial = next, partialAnswer{} // counted already
			}
			if chunk.Requeued {
				also.forward(chunk)
				started = false
				activityTimer.Stop()
				queueTimer.Reset(ttft)
				continue
			}
			if !started {
				started = true
				if !queueTimer.Stop() {
					select {
					case <-queueTimer.C:
					default:
					}
				}
			}
			resetActivity()
			partial.add(raw)
			if firstTokenAt.IsZero() && (chunk.Delta != "" || chunk.ReasoningDelta != "" || len(chunk.ToolCallsDelta) > 0) {
				firstTokenAt = time.Now()
			}
			if chunk.Model != "" {
				servedModel = chunk.Model
			}
			also.forward(chunk)
			if emptyChunk(chunk) {
				// A sign of life, not output: to open the answer on it would
				// settle that no upstream events are coming.
				continue
			}
			if chunk.Done && chunk.Error != "" {
				logRequestDone(req, nil, firstTokenAt, true, "error", servedModel)
				h.recordStats(req, nil, servedModel)
				if !tracked.wrote {
					// Nothing has gone out yet, so the caller can still get
					// a real error status, which SDKs know when to retry.
					workerError(w, chunk)
					return
				}
				h.writeStreamError(w, flusher, req, responsesStreamer, chunk.Error, chunk.ErrorStatus)
				return
			}
			// A worker that served the caller's own body sends the upstream's
			// events, which go out as they are: they carry what the router's
			// conversion would lose (thinking signatures, server tool
			// results, citations). The streamer stays in charge if it has
			// already begun, so the two never mix in one response.
			if req.SourceFmt == "anthropic" && chunk.Native != "" && !anthropicStreamer.Started() {
				nativeStream = true
			}
			if nativeStream {
				if chunk.Native != "" {
					writeSSE(w, chunk.Native)
					flusher.Flush()
				}
				if chunk.Done {
					logRequestDone(req, chunk.Usage, firstTokenAt, true, chunk.FinishReason, servedModel)
					h.recordDone(req, chunk, partial)
					return
				}
				continue
			}
			switch req.SourceFmt {
			case "anthropic":
				if events := anthropicStreamer.Delta(chunk); len(events) > 0 {
					for _, l := range events {
						writeSSE(w, l)
					}
					flusher.Flush()
				}
				if chunk.Done {
					logRequestDone(req, chunk.Usage, firstTokenAt, true, chunk.FinishReason, servedModel)
					h.recordDone(req, chunk, partial)
					for _, l := range anthropicStreamer.Done(chunk.FinishReason, chunk.Usage) {
						writeSSE(w, l)
					}
					flusher.Flush()
					return
				}
			case "openai-responses":
				if events := responsesStreamer.Delta(chunk); len(events) > 0 {
					for _, l := range events {
						writeSSE(w, l)
					}
					flusher.Flush()
				}
				if chunk.Done {
					logRequestDone(req, chunk.Usage, firstTokenAt, true, chunk.FinishReason, servedModel)
					h.recordDone(req, chunk, partial)
					for _, l := range responsesStreamer.Done(chunk.FinishReason, chunk.Usage) {
						writeSSE(w, l)
					}
					flusher.Flush()
					return
				}
			default: // "openai"
				if chunk.Delta != "" || chunk.ReasoningDelta != "" || len(chunk.ToolCallsDelta) > 0 {
					// A worker may put content and Done on the same chunk, as the
					// batch path does. Emit the content alone here and let the
					// terminal write below carry finish_reason and usage, so
					// neither the text nor the reason goes out twice. Chunks that
					// are not Done already look like this, so nothing changes for
					// a worker that streams content and completion separately.
					content := chunk
					content.Done = false
					content.FinishReason = ""
					content.Usage = nil
					writeSSE(w, openAIStreamer.Chunk(content))
					flusher.Flush()
				}
				if chunk.Done {
					logRequestDone(req, chunk.Usage, firstTokenAt, true, chunk.FinishReason, servedModel)
					h.recordDone(req, chunk, partial)
					// Emit final chunk with finish_reason and usage before [DONE].
					// Any content it carried went out above.
					final := chunk
					final.Delta = ""
					final.ReasoningDelta = ""
					final.ToolCallsDelta = nil
					writeSSE(w, openAIStreamer.Chunk(final))
					flusher.Flush()
					writeSSE(w, translate.OpenAISSEDone())
					flusher.Flush()
					return
				}
			}
		case <-keepAlive.C:
			io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		case <-queueTimer.C:
			apiLogger().Error("api: stream timeout", "request_id", req.ID, "timeout", ttft.String())
			h.giveUp(req.ID)
			streamError("request timed out waiting for a worker")
			return
		case <-activityTimer.C:
			apiLogger().Warn("api: stream worker silent", "request_id", req.ID, "timeout", activity.String())
			h.giveUp(req.ID)
			streamError("worker stopped responding")
			return
		case <-r.Context().Done():
			if onDisconnect != nil && onDisconnect(partial) {
				return // a pump owns the stream now; it will cancel if it needs to
			}
			apiLogger().Info("api: stream client disconnected", "request_id", req.ID)
			h.cancelRequest(req.ID)
			h.recordAbandoned(req, partial, ch)
			return
		}
	}
}

// batchResponse waits for a non-streaming answer. Three limits apply, since the
// answer itself only shows up at the end: the TTFT timeout until a worker first
// reports in, the activity timeout on its silence after that, and the batch
// timeout on the attempt as a whole. Only silence is retried. An attempt that ran
// out the batch timeout was working all along, so another would do the same work
// again and end the same way.
//
// onDisconnect carries the same contract as in streamResponse.
func (h *Handler) batchResponse(w http.ResponseWriter, r *http.Request, req *types.InferenceRequest, ch <-chan *types.ChunkMsg, also *tap, onDisconnect func(partialAnswer) bool) {
	batch := h.batchTimeout()
	activity := h.activityTimeout()
	// idle runs the TTFT timeout until the first chunk, keep-alives included,
	// and the activity timeout from then on.
	idle := time.NewTimer(h.ttftTimeout())
	defer idle.Stop()
	started := false
	// overall starts with the first chunk, so time in the queue is not counted.
	overall := time.NewTimer(batch)
	overall.Stop()
	defer overall.Stop()

	var sb, reasoning strings.Builder
	var toolCalls translate.ToolCalls
	// The upstream's own response, when a worker served the caller's body
	// natively; it goes back as it is.
	var nativeBody json.RawMessage
	var usage *types.UsageInfo
	finishReason := "stop"
	// See streamResponse: the concrete model behind req.Model, per attempt.
	var servedModel string
	var partial partialAnswer

	for {
		select {
		case got, open := <-ch:
			var chunk types.ChunkMsg
			if open {
				chunk = *got
			}
			if !open {
				// Channel closed without a Done chunk: the response was
				// truncated. Returning the partial accumulation as HTTP 200
				// would present an incomplete answer as complete, so fail.
				apiLogger().Warn("api: batch response ended without completion", "request_id", req.ID)
				serviceUnavailable(w, "response ended unexpectedly")
				return
			}
			raw := chunk
			chunk, next := also.receive(raw)
			if next != nil {
				ch, partial = next, partialAnswer{} // counted already
			}
			if chunk.Requeued {
				also.forward(chunk)
				started = false
				overall.Stop()
				idle.Reset(h.ttftTimeout())
				continue
			}
			if !started {
				started = true
				overall.Reset(batch)
			}
			idle.Reset(activity)
			partial.add(raw)
			also.forward(chunk)
			if chunk.Model != "" {
				servedModel = chunk.Model
			}
			// Accumulate before testing Done: a worker answering a non-streaming
			// request in one shot puts the whole response and the Done flag on the
			// same chunk, which is what llama.cpp's readBatch and the shim's
			// handleBatch both send. Finalising first dropped that content and
			// returned an empty message with a full token count.
			sb.WriteString(chunk.Delta)
			reasoning.WriteString(chunk.ReasoningDelta)
			toolCalls.Add(chunk.ToolCallsDelta)
			if len(chunk.NativeBody) > 0 {
				nativeBody = chunk.NativeBody
			}
			if chunk.Done && chunk.Error != "" {
				logRequestDone(req, nil, time.Time{}, false, "error", servedModel)
				h.recordStats(req, nil, servedModel)
				workerError(w, chunk)
				return
			}
			if chunk.Done {
				if chunk.FinishReason != "" {
					finishReason = chunk.FinishReason
				}
				if chunk.Usage != nil {
					usage = chunk.Usage
				}
				if usage == nil {
					h.recordPartial(req, partial)
				}
				if req.SourceFmt == "anthropic" && len(nativeBody) > 0 {
					h.recordStats(req, usage, servedModel)
					logRequestDone(req, usage, time.Time{}, false, finishReason, servedModel)
					w.Header().Set("Content-Type", "application/json")
					w.Write(nativeBody)
					return
				}
				h.writeBatch(w, req, sb.String(), reasoning.String(), finishReason, toolCalls.JSON(), usage, servedModel)
				return
			}
		case <-overall.C:
			apiLogger().Error("api: batch timeout", "request_id", req.ID, "timeout", batch.String())
			h.giveUp(req.ID)
			serviceUnavailable(w, "request timed out: the answer took longer than "+batch.String()+"; stream it, or raise timeouts.batch_minutes")
			return
		case <-idle.C:
			if !started {
				apiLogger().Error("api: batch request never started", "request_id", req.ID, "timeout", h.ttftTimeout().String())
				h.giveUp(req.ID)
				serviceUnavailable(w, "request timed out waiting for a worker")
				return
			}
			req.Attempts++
			if req.Attempts < types.MaxAttempts {
				apiLogger().Warn("api: batch worker silent, requeuing",
					"request_id", req.ID, "attempt", req.Attempts, "max_attempts", types.MaxAttempts)
				h.timeoutRequest(req.ID)
				// Drain any stale chunks from the cancelled dispatch.
			drainStale:
				for {
					select {
					case _, open := <-ch:
						if !open { // always ready, so this would never end
							break drainStale
						}
					default:
						break drainStale
					}
				}
				sb.Reset()
				reasoning.Reset()
				toolCalls.Reset()
				nativeBody = nil
				usage = nil
				finishReason = "stop"
				servedModel = ""
				// Coalesced followers were forwarded this attempt's partial
				// output as it arrived; drop it so the retry's response does
				// not arrive appended to it.
				also.reset()
				partial = partialAnswer{}
				if also != nil {
					also.again()
				}
				started = false
				overall.Stop()
				idle.Reset(h.ttftTimeout())
				continue
			}
			apiLogger().Error("api: batch worker silent", "request_id", req.ID, "timeout", activity.String(), "attempts", req.Attempts)
			h.giveUp(req.ID)
			serviceUnavailable(w, "worker stopped responding")
			return
		case <-r.Context().Done():
			if onDisconnect != nil && onDisconnect(partial) {
				return // a pump owns the stream now; it will cancel if it needs to
			}
			apiLogger().Info("api: batch client disconnected", "request_id", req.ID)
			h.cancelRequest(req.ID)
			h.recordAbandoned(req, partial, ch)
			return
		}
	}
}

func (h *Handler) writeBatch(w http.ResponseWriter, req *types.InferenceRequest, content, reasoning, finishReason string, toolCalls json.RawMessage, usage *types.UsageInfo, served string) {
	h.recordStats(req, usage, served)
	logRequestDone(req, usage, time.Time{}, false, finishReason, served)
	w.Header().Set("Content-Type", "application/json")
	var resp map[string]any
	switch req.SourceFmt {
	case "anthropic":
		resp = translate.AnthropicFullResponse(req.ID, req.Model, content, reasoning, finishReason, toolCalls, usage)
	case "openai-responses":
		resp = translate.OpenAIResponsesFullResponse(req.ID, req.Model, content, reasoning, finishReason, toolCalls, usage)
	default:
		resp = translate.OpenAIFullResponse(req.ID, req.Model, content, reasoning, finishReason, toolCalls, usage)
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		apiLogger().Error("api: encode response", "error", err)
	}
}

const (
	// perImagePromptWords / perAudioPromptWords approximate the prompt budget a
	// vision/audio content part consumes once the backend tokenises it,
	// expressed as word-equivalents (EstimateTokens multiplies words by 4/3).
	// Bounded constants keep a media part from being ignored entirely (0 tokens)
	// while never letting a base64 blob dominate the estimate. Approximate by
	// design — the context fast-fail only needs the right order of magnitude.
	perImagePromptWords = 600
	perAudioPromptWords = 400
	// rawFallbackWordCap bounds the whitespace-split fallback for content that
	// is neither a plain string nor a recognised parts array, so an unusual
	// structured shape cannot dominate the estimate.
	rawFallbackWordCap = 4096
	// jsonBytesPerWord is how much JSON makes a word-equivalent. Set on the
	// high side, as everything here, so that the estimate errs towards letting
	// a request through.
	jsonBytesPerWord = 8
)

// textWords estimates the length of s in words. Counting the gaps between them
// works for prose, but not for scripts that leave no gaps, where each character
// is most of a token, nor for code and data, which pack more into each run.
func textWords(s string) int {
	dense := 0 // characters of scripts written without spaces
	for _, r := range s {
		if r >= 0x0E00 && r <= 0x0FFF || r >= 0x1000 && r <= 0x109F || r >= 0x1780 && r <= 0x17FF || r >= 0x2E80 && r <= 0xD7AF || r >= 0xF900 && r <= 0xFAFF || r >= 0x20000 && r <= 0x3FFFF {
			dense++
		}
	}
	return max(len(strings.Fields(s)), (len(s)-3*dense)/jsonBytesPerWord) + dense*3/8
}

// analyzeMessages returns an approximate prompt word count and the sorted set of
// non-text input modalities present across all messages. Plain-string content
// is counted by words; a structured content-part array contributes its text
// parts' words plus a fixed word-equivalent allowance for each image/audio part
// (which would otherwise count as zero, under-estimating a vision prompt).
// Content that parses as neither falls back to a capped whitespace split.
func analyzeMessages(req *types.InferenceRequest) (wordCount int, modalities []string) {
	seen := map[string]bool{}
	addModality := func(m string) {
		if m == "" || seen[m] {
			return
		}
		seen[m] = true
		modalities = append(modalities, m)
	}
	// Tool definitions and calls are part of the prompt, and for an agent
	// often most of it.
	wordCount = len(req.Tools) / jsonBytesPerWord
	for _, m := range req.Messages {
		wordCount += len(m.ToolCalls) / jsonBytesPerWord
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			wordCount += textWords(s)
			continue
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(m.Content, &parts) == nil {
			for _, p := range parts {
				wordCount += textWords(p.Text)
				switch mod := types.ModalityForContentType(p.Type); mod {
				case types.ModalityVision, types.ModalityVideo:
					wordCount += perImagePromptWords
					addModality(mod)
				case types.ModalityAudio:
					wordCount += perAudioPromptWords
					addModality(mod)
				}
			}
			continue
		}
		if n := len(strings.Fields(string(m.Content))); n > rawFallbackWordCap {
			wordCount += rawFallbackWordCap
		} else {
			wordCount += n
		}
	}
	sort.Strings(modalities)
	return wordCount, modalities
}

func (h *Handler) OpenAI() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.enqueue(w, r, translate.OpenAIInbound)
	}
}

func (h *Handler) Anthropic() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		withAnthropicErrors(w, func(w http.ResponseWriter) {
			h.enqueue(w, r, func(body []byte) (*types.InferenceRequest, error) {
				return translate.AnthropicInboundNative(body, anthropicBeta(r))
			})
		})
	}
}

// anthropicBeta returns the caller's anthropic-beta header values, which may
// be repeated or comma-separated.
func anthropicBeta(r *http.Request) []string {
	var out []string
	for _, v := range r.Header.Values("anthropic-beta") {
		for _, b := range strings.Split(v, ",") {
			if b = strings.TrimSpace(b); b != "" {
				out = append(out, b)
			}
		}
	}
	return out
}

// AnthropicCountTokens serves POST /v1/messages/count_tokens. The answer is
// the router's own estimate, the one it checks context limits with, not a
// tokenizer count: the request names a model, but no worker is asked, so
// the figure is for sizing a conversation, not for billing.
func (h *Handler) AnthropicCountTokens() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		withAnthropicErrors(w, func(w http.ResponseWriter) { h.countTokens(w, r) })
	}
}

func (h *Handler) countTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := ExtractAPIKey(r)
	if key == "" || !h.Keys.ValidAPIKey(key) {
		unauthorised(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.maxRequestBytes())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		badRequest(w, "request body too large or unreadable")
		return
	}
	req, err := translate.AnthropicInboundNative(body, nil)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	// Counting is part of the messages API, so a key scoped away from
	// /v1/messages, or from this model, may not count either.
	var aliases map[string][]string
	if h.Aliases != nil {
		aliases = h.Aliases.AliasMap()
	}
	model, fl, _, err := h.fleetFor(h.Keys.OwnerFor(key)).target(req.Model, aliases)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if h.Access != nil {
		candidates := fl.candidates(model, aliases)
		if len(candidates) == 0 {
			// No worker serves it right now. Counting needs none, so
			// judge the name as asked rather than refuse outright.
			candidates = []string{model}
		}
		if allowed, reason := h.Access.AuthorizeModels(key, "/v1/messages", h.policyIP(r), model, candidates, h.modelAttrs(candidates)); len(allowed) == 0 {
			b, _ := json.Marshal(fmt.Sprintf("access to model %q denied: %s", req.Model, reason))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `{"error":{"message":%s,"type":"permission_error"}}`+"\n", b)
			return
		}
	}
	// What the alias adds is part of the prompt. One that would refuse the
	// request does so when it is sent.
	if rules, err := h.rulesFor(model); err == nil {
		rules.Apply(req)
	}
	wordCount, _ := analyzeMessages(req)
	tokens := types.EstimateTokens(wordCount, 0)
	if req.Native != nil && req.Native.Required {
		// Nothing was converted to count words in; fall back to the body's
		// size at about four bytes a token.
		tokens = len(body) / 4
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int{"input_tokens": tokens})
}

func (h *Handler) Responses() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.enqueue(w, r, translate.ResponsesInbound)
	}
}

// ModelList handles GET /v1/models returning an OpenAI-compatible model list.
// Includes real models (with context_window) plus aliases as additional entries.
func (h *Handler) ModelList() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := ExtractAPIKey(r)
		if key == "" || !h.Keys.ValidAPIKey(key) {
			unauthorised(w)
			return
		}
		// Only what a client open to this caller serves: a name listed here
		// is one they can send a request to.
		fl := h.fleetFor(h.Keys.OwnerFor(key))
		models := fl.models()
		var aliasMap map[string][]string
		if h.Aliases != nil {
			aliasMap = h.Aliases.AliasMap()
		}
		permitted := h.permittedModels(key, r, "", models)
		throughAlias := h.scopedAliases(key, r, aliasMap)

		type modelEntry struct {
			ID            string `json:"id"`
			Object        string `json:"object"`
			Created       int    `json:"created"`
			OwnedBy       string `json:"owned_by"`
			ContextWindow int    `json:"context_window,omitempty"`
		}

		// The models the caller can both use and reach, with context sizes for
		// alias resolution.
		ctxByModel := make(map[string]int, len(models))
		for _, m := range models {
			if permitted == nil || permitted[m] {
				ctxByModel[m], _ = fl.contextLimit([]string{m})
			}
		}

		entries := make([]modelEntry, 0, len(models))
		for _, m := range models {
			ctx, ok := ctxByModel[m]
			if !ok {
				continue
			}
			entries = append(entries, modelEntry{
				ID:            m,
				Object:        "model",
				Created:       0,
				OwnedBy:       "system",
				ContextWindow: ctx,
			})
		}

		// Add alias entries: context_window = minimum of all reachable targets
		for alias, targets := range aliasMap {
			minCtx := 0
			usable := false
			for _, t := range targets {
				ctx, ok := ctxByModel[t]
				if !ok && throughAlias[alias][t] && fl.serves([]string{t}) {
					ctx, _ = fl.contextLimit([]string{t})
					ok = true
				}
				if !ok {
					continue
				}
				usable = true
				if ctx > 0 {
					if minCtx == 0 || ctx < minCtx {
						minCtx = ctx
					}
				}
			}
			if !usable {
				continue
			}
			entries = append(entries, modelEntry{
				ID:            alias,
				Object:        "model",
				Created:       0,
				OwnedBy:       "system",
				ContextWindow: minCtx,
			})
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   entries,
		})
	}
}

// ModelSlots handles GET /v1/models/slots, a non-standard (llmesh-specific)
// endpoint returning each model the caller can currently obtain a slot on,
// with the number of available slots. Access is governed by per-client
// owner-slot reservations: a model is returned only when the caller's key can
// acquire at least one slot on it right now. Aliases that resolve to a listed
// model are included so callers know every name that reaches that capacity.
func (h *Handler) ModelSlots() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := ExtractAPIKey(r)
		if key == "" || !h.Keys.ValidAPIKey(key) {
			unauthorised(w)
			return
		}
		slots := h.fleetFor(h.Keys.OwnerFor(key)).slots()
		names := make([]string, 0, len(slots))
		for _, s := range slots {
			names = append(names, s.Model)
		}
		permitted := h.permittedModels(key, r, "", names)
		var throughAlias map[string]map[string]bool

		// Invert alias→targets into model→[]aliases.
		aliasesByModel := make(map[string][]string)
		if h.Aliases != nil {
			aliases := h.Aliases.AliasMap()
			throughAlias = h.scopedAliases(key, r, aliases)
			for alias, targets := range aliases {
				for _, t := range targets {
					aliasesByModel[t] = append(aliasesByModel[t], alias)
				}
			}
		}

		type slotEntry struct {
			Model          string   `json:"model"`
			AvailableSlots int      `json:"available_slots"`
			TotalSlots     int      `json:"total_slots"`
			ContextWindow  int      `json:"context_window,omitempty"`
			Aliases        []string `json:"aliases,omitempty"`
		}
		entries := make([]slotEntry, 0, len(slots))
		for _, s := range slots {
			// Only surface models the key can actually use right now.
			if s.AvailableSlots <= 0 || (permitted != nil && !permitted[s.Model]) {
				continue
			}
			al := aliasesByModel[s.Model]
			sort.Strings(al)
			entries = append(entries, slotEntry{
				Model:          s.Model,
				AvailableSlots: s.AvailableSlots,
				TotalSlots:     s.TotalSlots,
				ContextWindow:  s.ContextSize,
				Aliases:        al,
			})
		}
		// A key scoped to an alias knows its models only by that name. They may
		// share the same slots, so the alias has those of its best one.
		for alias, models := range throughAlias {
			best := slotEntry{Model: alias}
			for _, s := range slots {
				if models[s.Model] && !permitted[s.Model] && s.AvailableSlots > best.AvailableSlots {
					best.AvailableSlots, best.TotalSlots, best.ContextWindow = s.AvailableSlots, s.TotalSlots, s.ContextSize
				}
			}
			if best.AvailableSlots > 0 {
				entries = append(entries, best)
			}
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Model < entries[j].Model })

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   entries,
		})
	}
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

// writeSSE writes one SSE event (payload plus the terminating blank line) using
// direct string writes rather than fmt.Fprintf, avoiding format-string parsing
// and reflection on the per-token streaming hot path.
func writeSSE(w io.Writer, payload string) {
	io.WriteString(w, payload)
	io.WriteString(w, "\n\n")
}

// writeStreamError emits a protocol-appropriate terminal error into an
// already-committed SSE stream. Once keep-alive pings have flushed the 200
// response, an HTTP error status can no longer be sent, so a timeout or
// abnormal close must be surfaced as an in-band error event followed by the
// stream terminator — otherwise the client sees a stream that just stops.
//
// rs is the request's Responses streamer, nil for other formats: a Responses
// failure event carries the output so far and continues its sequence numbers.
// status is what the failure would have been reported with, and picks the
// error's type.
func (h *Handler) writeStreamError(w io.Writer, flusher http.Flusher, req *types.InferenceRequest, rs *translate.ResponsesStreamer, message string, status int) {
	switch req.SourceFmt {
	case "anthropic":
		writeSSE(w, translate.AnthropicErrorEvent(anthropicErrorType(status), message))
	case "openai-responses":
		if rs == nil {
			rs = translate.NewResponsesStreamer(req.ID, req.Model)
		}
		for _, l := range rs.Error(responsesErrorCode(status), message) {
			writeSSE(w, l)
		}
	default:
		errType := "server_error"
		if status != http.StatusInternalServerError {
			errType = workerErrorType(status)
		}
		writeSSE(w, translate.OpenAISSEError(errType, message))
		writeSSE(w, translate.OpenAISSEDone())
	}
	flusher.Flush()
}

// logRequestDone emits the "api: request completed" structured log with timing and token stats.
// For streaming requests, firstTokenAt is used to compute TTFT (queue wait + prompt eval + first token)
// for streaming requests. Generation speed is on the hub's "attempt finished" line,
// which has the backend's own timings. Pass zero time for batch requests.
// served is the concrete model the hub reported, or empty if none reached us.
func logRequestDone(req *types.InferenceRequest, usage *types.UsageInfo, firstTokenAt time.Time, stream bool, finishReason, served string) {
	now := time.Now()
	elapsed := now.Sub(req.EnqueuedAt)
	model := attributedModel(req, served)
	args := []any{
		"request_id", req.ID,
		"model", model,
	}
	// Carry the caller's name too when it differs, so a request routed by alias
	// can be read off one line instead of joined against the dispatch log.
	if model != req.Model {
		args = append(args, "requested_model", req.Model)
	}
	args = append(args,
		"owner", req.Owner,
		"elapsed_ms", elapsed.Milliseconds(),
		"stream", stream,
		"finish_reason", finishReason,
	)
	if usage != nil {
		args = append(args, "prompt_tokens", usage.PromptTokens, "completion_tokens", usage.CompletionTokens)
		if stream && !firstTokenAt.IsZero() {
			ttftMs := firstTokenAt.Sub(req.EnqueuedAt).Milliseconds()
			args = append(args, "ttft_ms", ttftMs)
		}
	}
	apiLogger().Info("api: request completed", args...)
}

// maskKey returns a log-safe identifier for an API key: a short non-secret
// prefix for a plausibly-real key, or "****" for anything too short to mask
// (never the raw key material — a mistyped real key must not land in logs).
func maskKey(key string) string {
	if len(key) < 12 {
		return "****"
	}
	return key[:8] + "…"
}

// sanitizeModel returns a safe string for logging before parsing succeeds.
func sanitizeModel(req *types.InferenceRequest) string {
	if req == nil {
		return "<nil>"
	}
	return req.Model
}

// priorityName converts a Priority int to a display string.
func priorityName(p int) string {
	switch p {
	case 0:
		return "high"
	case 2:
		return "low"
	default:
		return "normal"
	}
}

// modelAttrs describes candidate models for policies that read model
// attributes. Only what the router knows cheaply is included; an attribute a
// policy names but the request lacks counts against the caller.
func (h *Handler) modelAttrs(models []string) map[string]map[string]any {
	if len(h.ModelAttrs) == 0 || len(models) == 0 {
		return nil
	}
	out := make(map[string]map[string]any, len(models))
	for _, m := range models {
		attrs := map[string]any{}
		for _, src := range h.ModelAttrs {
			for k, v := range src.ModelAttrs(m) {
				attrs[k] = v
			}
		}
		if len(attrs) > 0 {
			out[m] = attrs
		}
	}
	return out
}

// permittedModels returns the subset of models the key may use, as a set, or
// nil when no authorizer is configured (everything is permitted). asked is the
// alias they are reached by, if any.
func (h *Handler) permittedModels(key string, r *http.Request, asked string, models []string) map[string]bool {
	if h.Access == nil {
		return nil
	}
	allowed, _ := h.Access.AuthorizeModels(key, r.URL.Path, h.policyIP(r), asked, models, h.modelAttrs(models))
	set := make(map[string]bool, len(allowed))
	for _, m := range allowed {
		set[m] = true
	}
	return set
}

// scopedAliases returns, for each alias the key is scoped to by name, the
// targets it may reach that way.
func (h *Handler) scopedAliases(key string, r *http.Request, aliases map[string][]string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	if h.Access == nil {
		return out
	}
	for _, alias := range h.Access.ScopeAliases(key) {
		if targets := aliases[alias]; len(targets) > 0 {
			out[alias] = h.permittedModels(key, r, alias, targets)
		}
	}
	return out
}

func (h *Handler) rulesFor(alias string) (*behaviour.Rules, error) {
	if h.Rules == nil {
		return nil, nil
	}
	return h.Rules.AliasRules(alias)
}

// otherModels lists the candidates for a request, without the one named, that
// can take it now; nil if there are none.
func (h *Handler) otherModels(req *types.InferenceRequest, candidates []string, not string) []string {
	fl := h.fleetFor(req.Owner)
	if req.TargetClient != "" {
		fl.clients = slices.DeleteFunc(fl.clients, func(c fleetClient) bool { return c.Token != req.TargetClient })
	}
	var out []string
	for _, m := range candidates {
		one := []string{m}
		if m == not || !fl.serves(one) || !fl.takesInput(one, req.Modalities) {
			continue
		}
		if largest, unknown := fl.contextLimit(one); largest > 0 && !unknown && largest < req.ContextTokens {
			continue
		}
		out = append(out, m)
	}
	return out
}

// policyIP is the caller's address, for access policies and the log.
func (h *Handler) policyIP(r *http.Request) string { return clientip.From(r, h.ProxyHops) }
