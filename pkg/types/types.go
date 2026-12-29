// pkg/types/types.go
package types

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Input modality slugs. ModalityText is a sentinel meaning "capabilities are
// known": a client that has determined what its backend accepts always
// advertises at least ModalityText, so an empty advertised set can be told
// apart on the wire from a known text-only backend.
const (
	ModalityText   = "text"
	ModalityVision = "vision"
	ModalityAudio  = "audio"
	ModalityVideo  = "video"
)

// ModalityForContentType maps an OpenAI/Anthropic/Responses content-part "type"
// to the non-text input modality it requires, or "" for plain-text or unknown
// parts. Matching is substring-based so it covers the various spellings
// ("image_url", "input_image", "image"; "input_audio", "audio"; "video_url").
func ModalityForContentType(t string) string {
	switch {
	case strings.Contains(t, "image"):
		return ModalityVision
	case strings.Contains(t, "audio"):
		return ModalityAudio
	case strings.Contains(t, "video"):
		return ModalityVideo
	default:
		return ""
	}
}

// ModalitiesCompatible reports whether a client advertising the given input
// modalities can serve a request requiring `required` (non-text) modalities.
// An empty advertised set means the client's capabilities are unknown, so it is
// treated as compatible and never excluded — this preserves pass-through for
// backends that don't report their capabilities.
func ModalitiesCompatible(advertised, required []string) bool {
	if len(required) == 0 || len(advertised) == 0 {
		return true
	}
	for _, r := range required {
		found := false
		for _, a := range advertised {
			if a == r {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Priority tiers — lower number = higher priority
type Priority int

const (
	PriorityHigh   Priority = 0
	PriorityNormal Priority = 1
	PriorityLow    Priority = 2
)

// PriorityFromString parses a priority string ("high", "normal", "low").
// Any unrecognised value maps to PriorityNormal.
func PriorityFromString(s string) Priority {
	switch s {
	case "high":
		return PriorityHigh
	case "low":
		return PriorityLow
	default:
		return PriorityNormal
	}
}

// Message is one turn in OpenAI chat-completions shape, which is the router's
// internal form whatever API the caller used: ingress converts Anthropic and
// Responses requests into it. Content is a JSON string or an array of OpenAI
// content parts (text, image_url, input_audio).
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
	// ReasoningContent is an assistant turn's chain of thought, as the caller
	// sent it back. Templates of reasoning models render it for the turns of
	// a tool loop in progress; without it the model loses its plan between
	// steps, and the prompt no longer matches what the backend has cached.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// InferenceRequest is the canonical internal representation of an LLM request.
type InferenceRequest struct {
	ID        string    `json:"id"`
	Model     string    `json:"model"`
	Messages  []Message `json:"messages"`
	MaxTokens int       `json:"max_tokens"`
	// Temperature and TopP are pointers so an explicit 0 (e.g. greedy decoding)
	// is distinguishable from "unset". nil means the caller did not specify the
	// value and the backend default applies.
	Temperature *float64        `json:"temperature,omitempty"`
	TopP        *float64        `json:"top_p,omitempty"`
	Stop        []string        `json:"stop,omitempty"` // stop sequences; forwarded to the backend
	Stream      bool            `json:"stream"`
	Tools       json.RawMessage `json:"tools,omitempty"`
	ToolChoice  json.RawMessage `json:"tool_choice,omitempty"`
	SourceFmt   string          `json:"source_fmt"` // "openai" | "anthropic" | "openai-responses"
	Priority    Priority        `json:"priority"`
	Owner       string          `json:"owner"`                   // username of the API-key holder
	APIKeyLabel string          `json:"api_key_label,omitempty"` // "owner/label" of the key used
	WordCount   int             `json:"word_count,omitempty"`    // approximate word count across all messages
	// ContextTokens is the context window a client needs for this request,
	// estimated at admission; 0 is unknown. Router-internal.
	ContextTokens int `json:"-"`
	// TargetClient is the client token hash the caller pinned this request to
	// ("model@client"); empty means any client. Router-internal.
	TargetClient string `json:"-"`
	// KeyHash identifies the API key that made the request, so that one still
	// waiting when its key is withdrawn is not run. Never sent to a client.
	KeyHash string `json:"-"`
	// PrefixChain identifies the prompt's beginnings (reqopt.PrefixChain), for
	// finding a client that has evaluated one of them. Router-internal.
	PrefixChain []uint64 `json:"-"`
	// WarmBlocks is how much of PrefixChain the client was expected to hold
	// when the request was dispatched. Router-internal.
	WarmBlocks int `json:"-"`
	// Coalesced marks a request answered from another's run, whose tokens
	// are counted there. Router-internal.
	Coalesced bool `json:"-"`
	// Modalities lists the non-text input modalities this request carries
	// (e.g. "vision", "audio"), detected from message content parts at ingress.
	// Empty for plain-text requests. Used to route to capable clients.
	Modalities []string  `json:"modalities,omitempty"`
	EnqueuedAt time.Time `json:"enqueued_at"`
	Attempts   int       `json:"attempts,omitempty"` // number of times this request has errored and been retried
	// RequestedModel is Model as the caller asked for it, which may be an alias
	// or "any". Model is rewritten to a concrete name at dispatch, so without
	// this a retry would be pinned to the very model that just failed. Set by
	// the scheduler immediately before the rewrite; restored by the hub before
	// a request is released back to the queue so the retry re-resolves.
	RequestedModel string `json:"requested_model,omitempty"`
	// AllowedModels, when non-nil, lists the concrete models this request's
	// caller may use, decided at admission. An alias or "any" only ever
	// resolves to one of them, so a caller permitted one target of an alias
	// cannot be dispatched to another. nil means unrestricted.
	AllowedModels []string `json:"allowed_models,omitempty"`
	// Params holds the optional generation settings that have no field of
	// their own (response_format, seed, penalties, top_k, ...), keyed by their
	// OpenAI chat-completions name. Ingress fills it from an allowlist, so a
	// caller cannot reach backend settings the worker owns (chat_template,
	// cache_prompt); workers copy it into the backend request body.
	Params map[string]json.RawMessage `json:"params,omitempty"`
	// Native is the caller's request as it was sent, for a worker whose
	// model takes that API format verbatim (ModelInfo.Native). The scheduler
	// sends a worker either Native or the converted Messages, never both.
	Native *NativeRequest `json:"native,omitempty"`
}

// NativeFormatAnthropic is the Anthropic Messages API, in NativeRequest.Format
// and ModelInfo.Native.
const NativeFormatAnthropic = "anthropic"

// NativeRequest carries a request body in the caller's own API format.
type NativeRequest struct {
	Format string          `json:"format"`
	Body   json.RawMessage `json:"body"`
	// Beta is the caller's anthropic-beta header values, which switch on
	// features the body may use (interleaved thinking, for one).
	Beta []string `json:"beta,omitempty"`
	// Required marks a request the router could not convert, so only a
	// worker taking the format natively can serve it. Messages is then
	// empty, and Reason says what could not be converted.
	Required bool   `json:"required,omitempty"`
	Reason   string `json:"-"`
}

// TakesNative reports whether a model advertising formats can be sent the
// request's native body.
func (r *InferenceRequest) TakesNative(formats []string) bool {
	return r.Native != nil && slices.Contains(formats, r.Native.Format)
}

// ForModel is the request as one worker should receive it: the native body
// for a model that takes it, the converted messages otherwise. Sending only
// one keeps the job within the worker's WebSocket frame limit.
func (r InferenceRequest) ForModel(formats []string) InferenceRequest {
	if r.TakesNative(formats) {
		r.Messages, r.Tools, r.ToolChoice, r.Params = nil, nil, nil, nil
	} else {
		r.Native = nil
	}
	return r
}

// ModelAllowed reports whether the request may run on a concrete model.
func (r *InferenceRequest) ModelAllowed(model string) bool {
	if r.AllowedModels == nil {
		return true
	}
	for _, m := range r.AllowedModels {
		if m == model {
			return true
		}
	}
	return false
}

// ForWorker returns the request as a worker should receive it: without who
// sent it. A worker needs the prompt and parameters, not the requester's
// username or key label, and sharing puts jobs on other people's machines.
func (r InferenceRequest) ForWorker() InferenceRequest {
	r.Owner = ""
	r.APIKeyLabel = ""
	r.AllowedModels = nil
	return r
}

// RequestOptimization holds the router-wide toggles that shape inbound requests
// before dispatch. Those that change what is sent, or could change an answer,
// default to off; DefaultRequestOptimization has the rest. Configured via the admin portal and read on the
// per-request hot path, so callers should cache the value rather than refetch.
type RequestOptimization struct {
	// Coalesce answers identical requests that are in flight together, from
	// one owner, with a single run. Callers asking several times for varied
	// samples get the same one, so it is opt-in.
	Coalesce bool `json:"coalesce"`
	// CoalesceNormalize canonicalises message content (JSON key ordering +
	// whitespace) when computing the dedup hash, so semantically identical
	// requests coalesce even if their JSON byte layout differs. Hash-only;
	// never changes what is sent to the model. Needs Coalesce.
	CoalesceNormalize bool `json:"coalesce_normalize"`
	// PrefixAffinity prefers the client that has been sent the longest part of
	// a prompt's beginning before, whose backend may still have it evaluated.
	PrefixAffinity bool `json:"prefix_affinity"`
	// PrefixWait briefly keeps a request from a free client when a busy one
	// is known to hold much more of its prompt. Needs PrefixAffinity.
	PrefixWait bool `json:"prefix_wait"`
	// DropSystemLines removes lines beginning with any of these from the
	// system prompt, for text that changes between requests and so spoils
	// prompt caching. Requests passed on in the caller's own format keep them.
	DropSystemLines []string `json:"drop_system_lines,omitempty"`
	// CleanRequests drops empty/null messages and trims leading/trailing
	// whitespace on plain-string content. Conservative; structured content
	// (tool/multimodal blocks) is left untouched.
	CleanRequests bool `json:"clean_requests"`
	// CleanAggressive additionally collapses interior whitespace runs in
	// plain-string content. Higher token savings, higher risk of altering
	// model output. Only takes effect when CleanRequests is also on.
	CleanAggressive bool `json:"clean_aggressive"`
	// ClampParams clamps out-of-range sampling parameters (temperature, top_p)
	// into their valid ranges rather than forwarding invalid values.
	ClampParams bool `json:"clamp_params"`
	// ClearOldResults removes the oldest tool results from a prompt that comes
	// near the context window.
	ClearOldResults bool `json:"clear_old_results"`
	// DedupResults replaces a tool result with a reference when an earlier
	// one in the same request is identical.
	DedupResults bool `json:"dedup_results"`
	// CompactJSON removes insignificant whitespace from tool results that are
	// JSON as a whole.
	CompactJSON bool `json:"compact_json"`
	// ResponseCache repeats a stored answer to a user who sends exactly the
	// same request again within ResponseCacheTTL, if it has temperature 0 or
	// the caller accepts it.
	ResponseCache bool `json:"response_cache"`

	OptimizationTuning
}

// OptimizationTuning is how strongly the options act. DefaultOptimizationTuning
// has the values that apply until an admin sets others.
type OptimizationTuning struct {
	// WarmHeadStartSeconds is how much earlier a request counts as having
	// arrived on a client that has seen all of its prompt.
	WarmHeadStartSeconds int `json:"warm_head_start_seconds"`
	// JobCostTokens is how many matching prompt tokens one job already running
	// on a client outweighs.
	JobCostTokens int `json:"job_cost_tokens"`
	// MaxWaitSeconds caps the wait for a busy client (PrefixWait).
	MaxWaitSeconds int `json:"max_wait_seconds"`
	// ClearAtPercent of the context window is where ClearOldResults starts,
	// and KeepResults how many of the newest results it never clears.
	ClearAtPercent int `json:"clear_at_percent"`
	KeepResults    int `json:"keep_results"`
	// MinRepeatChars is the shortest result DedupResults replaces.
	MinRepeatChars int `json:"min_repeat_chars"`
	// ResponseCacheMinutes is how long an answer is kept, and ResponseCacheMB
	// how much memory all of them may take.
	ResponseCacheMinutes int `json:"response_cache_minutes"`
	ResponseCacheMB      int `json:"response_cache_mb"`
}

func DefaultOptimizationTuning() OptimizationTuning {
	return OptimizationTuning{
		WarmHeadStartSeconds: 30, JobCostTokens: 2000, MaxWaitSeconds: 20,
		ClearAtPercent: 80, KeepResults: 5, MinRepeatChars: 2000,
		ResponseCacheMinutes: 10, ResponseCacheMB: 64,
	}
}

// DefaultRequestOptimization is what applies until an admin chooses: the
// options that only affect where and when a request runs.
func DefaultRequestOptimization() RequestOptimization {
	return RequestOptimization{PrefixAffinity: true, PrefixWait: true, OptimizationTuning: DefaultOptimizationTuning()}
}

// --- WebSocket message types ---
// All WS messages include a "type" field for dispatch.

// ModelInfo describes a model a client supports.
type ModelInfo struct {
	Name         string `json:"name"`
	ContextSize  int    `json:"context_size,omitempty"`  // n_ctx: configured context window in tokens; 0 = unknown
	ContextTrain int    `json:"context_train,omitempty"` // n_ctx_train: model's training context length; 0 = unknown
	// Modalities lists the input modalities this backend accepts. When the
	// client has determined its capabilities it includes at least
	// ModalityText plus any detected extras ("vision", "audio"). Empty means
	// the capabilities are unknown (the backend did not report them and none
	// were configured), in which case the router never excludes the client.
	Modalities []string `json:"modalities,omitempty"`
	// Native lists the caller API formats this model takes verbatim, as
	// NativeRequest.Format names them: a shim fronting Anthropic's API with
	// native enabled reports "anthropic". Such a model is sent the caller's
	// own request body instead of the router's conversion of it.
	Native []string `json:"native,omitempty"`
	// MaxConcurrent is how many jobs this model can run at once, when that is
	// fewer than the worker's total: a worker may front a four-slot server and
	// a one-slot one. 0 means only the worker's total limits it.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
}

// ModelSlots reports live inference-slot availability for one model from the
// perspective of a particular caller (owner). AvailableSlots is how many slots
// the caller could acquire right now; TotalSlots is the caller-usable capacity
// ceiling. Both account for per-client owner-slot reservations, so they mirror
// what the scheduler would actually grant that caller. ContextSize is the
// largest configured context window advertised for the model.
type ModelSlots struct {
	Model          string
	AvailableSlots int
	TotalSlots     int
	ContextSize    int
}

// RegisterMsg is sent by the client on connect to advertise capabilities.
type RegisterMsg struct {
	Type          string      `json:"type"` // "register"
	Models        []ModelInfo `json:"models"`
	MaxConcurrent int         `json:"max_concurrent"`
	Version       string      `json:"version,omitempty"`
	// Kind says what serves the models: "llama.cpp" for llmesh-client, "shim"
	// for llmesh-shim (typically a paid API). Empty from older workers.
	Kind string `json:"kind,omitempty"`
}

// JobMsg is sent by the router to dispatch an inference request to a client.
type JobMsg struct {
	Type    string           `json:"type"` // "job"
	Request InferenceRequest `json:"request"`
}

// UsageInfo carries token counts from the model. The cache fields are best-effort
// pass-through: they are populated only when the backend reports prompt-cache
// accounting, and left zero otherwise. They use neutral internal names; the
// translate layer maps them onto each API's own usage shape on the way out.
type UsageInfo struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// CacheReadTokens is the number of prompt tokens served from a warm cache
	// (OpenAI usage.prompt_tokens_details.cached_tokens; Anthropic
	// usage.cache_read_input_tokens). A subset of PromptTokens.
	CacheReadTokens int `json:"cache_read_tokens,omitempty"`
	// CacheCreationTokens is the number of prompt tokens written to the cache on
	// this request (Anthropic usage.cache_creation_input_tokens). Backends that
	// only do automatic caching (llama.cpp, ds4) do not report this.
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
	// Timings carries the backend's own split of prompt-evaluation versus
	// token-generation time, when it reports one. nil for backends that don't.
	Timings *Timings `json:"timings,omitempty"`
}

// MaxTokensPerRequest bounds what one request can be counted as. Token counts
// come from workers, so they are not trusted to be sane.
const MaxTokensPerRequest = 1_000_000_000

// maxTimingMS likewise bounds a reported duration, to about eleven days.
const maxTimingMS = 1e9

// Clamp returns u with every figure within bounds, so that no sum of them can
// overflow. Nil stays nil.
func (u *UsageInfo) Clamp() *UsageInfo {
	if u == nil {
		return nil
	}
	tokens := func(n int) int { return min(max(n, 0), MaxTokensPerRequest) }
	ms := func(v float64) float64 { return min(max(v, 0), maxTimingMS) }
	c := *u
	c.PromptTokens, c.CompletionTokens = tokens(u.PromptTokens), tokens(u.CompletionTokens)
	c.TotalTokens = min(max(u.TotalTokens, 0), 2*MaxTokensPerRequest)
	c.CacheReadTokens, c.CacheCreationTokens = tokens(u.CacheReadTokens), tokens(u.CacheCreationTokens)
	if t := u.Timings; t != nil {
		c.Timings = &Timings{PromptN: tokens(t.PromptN), PromptMS: ms(t.PromptMS), PredictedN: tokens(t.PredictedN), PredictedMS: ms(t.PredictedMS)}
	}
	return &c
}

// Timings is a backend-reported breakdown of where a request's wall-clock time
// went, split between prompt evaluation (prefill) and token generation (decode).
//
// It rides on UsageInfo because both are known only at completion and travel the
// same path, and it is never rendered into an API response — the translate layer
// builds each protocol's usage object field by field. The router prefers these
// numbers over its own observations when present, because they exclude queueing
// and network transit and so measure the backend itself. Absent (nil), the router
// falls back to what it can see from the outside: dispatch → first token as
// prefill, first token → done as decode. Streaming-only, hence the preference.
//
// Field names mirror llama.cpp's `timings` object, which is the primary source.
type Timings struct {
	// PromptN is the number of prompt tokens actually evaluated. Excludes tokens
	// served from the KV cache, so it can be far below UsageInfo.PromptTokens on
	// a warm cache hit — pair it with PromptMS, not with PromptTokens.
	PromptN int `json:"prompt_n,omitempty"`
	// PromptMS is the wall-clock time spent evaluating those prompt tokens.
	PromptMS float64 `json:"prompt_ms,omitempty"`
	// PredictedN is the number of tokens generated.
	PredictedN int `json:"predicted_n,omitempty"`
	// PredictedMS is the wall-clock time spent generating them.
	PredictedMS float64 `json:"predicted_ms,omitempty"`
}

// Usable reports whether the timings carry at least one complete
// tokens-and-duration pair, and so can contribute a throughput measurement.
// A backend that reports the field but populates it with zeros is not usable.
func (t *Timings) Usable() bool {
	if t == nil {
		return false
	}
	return (t.PromptN > 0 && t.PromptMS > 0) || (t.PredictedN > 0 && t.PredictedMS > 0)
}

// MinObservedMS is the shortest time the router will work out a generation speed
// over when it has only the arrival of the output to go by. Less than this is an
// answer that came all at once, or too short to time from outside.
const MinObservedMS = 100

// EvaluatedTokens is how many prompt tokens a backend evaluated, given the number
// it said, the length of the prompt and how much of that was cached. Some servers
// include the cached tokens in the number, though they took no time.
func EvaluatedTokens(reported, prompt, cached int) int {
	if cached > 0 {
		return max(0, min(reported, prompt-cached))
	}
	return reported
}

// ChunkMsg is sent by the client for each token chunk (or full response if non-streaming).
type ChunkMsg struct {
	Type           string          `json:"type"` // "chunk"
	RequestID      string          `json:"request_id"`
	Delta          string          `json:"delta"`
	ToolCallsDelta json.RawMessage `json:"tool_calls_delta,omitempty"`
	// ReasoningDelta carries chain-of-thought text for models that separate it
	// from the answer. llama.cpp puts it in the delta's reasoning_content when
	// started with a --reasoning-format that parses thinking out of the token
	// stream, and leaves content empty for the whole thinking phase. Dropping
	// it loses most of a reasoning model's output, which reads to the caller
	// like a response that stopped early.
	ReasoningDelta string     `json:"reasoning_delta,omitempty"`
	Done           bool       `json:"done"`
	FinishReason   string     `json:"finish_reason,omitempty"`
	Usage          *UsageInfo `json:"usage,omitempty"`
	// Model is the concrete model that produced this chunk, stamped by the hub
	// from the in-flight job record on the way to the HTTP handler. The handler
	// holds its own copy of the request, still carrying the name the caller
	// asked for — which may be an alias or "any" — so this is the only way it
	// learns what actually ran. Router-internal: never marshalled, so a client
	// cannot set it and an older client does not need to.
	Model string `json:"-"`
	// Error, on a Done chunk, is why the request failed, for the handler to
	// report to the caller. Router-internal, like Model.
	Error string `json:"-"`
	// Requeued says the attempt failed before any output and the request is
	// back in the queue, so its handler waits for a worker again instead of
	// timing the silence of one that is gone. Router-internal, like Model.
	Requeued bool `json:"-"`
	// ErrorStatus is the HTTP status to report Error with, and RetryAfter the
	// seconds to ask the caller to wait, if any. Router-internal too.
	ErrorStatus int `json:"-"`
	RetryAfter  int `json:"-"`
	// Native is the upstream's own stream events behind this chunk, in SSE
	// form ("event: x\ndata: {...}", separated by blank lines), when a worker
	// served the request's NativeRequest. The fields above still describe the
	// same output, for stats and for callers that cannot take the raw form.
	Native string `json:"native,omitempty"`
	// NativeBody is the upstream's whole response body, on the Done chunk of
	// a non-streaming request served natively.
	NativeBody json.RawMessage `json:"native_body,omitempty"`
}

// ErrorMsg is sent by the client when inference fails.
type ErrorMsg struct {
	Type      string `json:"type"` // "error"
	RequestID string `json:"request_id"`
	Message   string `json:"message"`
	// Final marks an error that another attempt would repeat — the backend
	// rejected the request itself (malformed, or too large for it) — so the
	// router fails it at once, with Message, instead of retrying.
	Final bool `json:"final,omitempty"`
	// Status is the HTTP status the backend refused the request with, and
	// RetryAfter the seconds it asked callers to wait. Both are zero when the
	// failure was not such an answer, and from workers that predate them.
	Status     int `json:"status,omitempty"`
	RetryAfter int `json:"retry_after,omitempty"`
}

// CancelMsg is sent by the router to abort an in-flight inference on the client.
type CancelMsg struct {
	Type      string `json:"type"` // "cancel"
	RequestID string `json:"request_id"`
}

// ReleaseMsg is sent by a client to return a job to the router queue.
// The router re-queues the request for another client to handle.
type ReleaseMsg struct {
	Type      string `json:"type"` // "release"
	RequestID string `json:"request_id"`
	Reason    string `json:"reason"` // "model_failed" | "timeout" | ReleaseShutdown | ReleaseBusy
}

// Release reasons with a meaning to the router.
const (
	// ReleaseShutdown: the worker is stopping. The router sends it no more
	// jobs, so a released job is not dispatched straight back to it.
	ReleaseShutdown = "client_shutdown"
	// ReleaseBusy: requests made to the worker's local API hold the slot the
	// job would need. Requeued without using up an attempt; only sent to a
	// router that announced FeatureLocalBusy.
	ReleaseBusy = "client_busy"
)

// LocalBusyMsg is sent by a worker to report how many of its slots requests
// made to its local API are using or waiting for. The router counts them as
// busy, since it cannot see that load any other way.
type LocalBusyMsg struct {
	Type  string `json:"type"` // "local_busy"
	Slots int    `json:"slots"`
}

// RegisteredMsg acknowledges a worker's registration and lists the protocol
// features this router supports. Older workers ignore it; a worker that gets
// no acknowledgement assumes none.
type RegisteredMsg struct {
	Type     string   `json:"type"` // "registered"
	Features []string `json:"features,omitempty"`
}

// FeatureLocalBusy: the router accepts LocalBusyMsg and requeues a
// ReleaseBusy job without counting an attempt.
const FeatureLocalBusy = "local_busy"

// FeatureDrain: the router accepts DrainingMsg.
const FeatureDrain = "drain"

// DrainingMsg is sent by a worker that is shutting down but letting its jobs
// in flight finish. The router sends it no new jobs; the connection stays up
// until the jobs end or the worker hands them back.
type DrainingMsg struct {
	Type string `json:"type"` // "draining"
}

// MaxAttempts is the total number of times a request may be dispatched before
// being failed back to the caller (initial attempt + retries on client errors/disconnects).
// Defined here so the api package can use it without importing hub.
const MaxAttempts = 3

// How an attempt at a request ended, in Attempt.Outcome.
const (
	OutcomeOK      = "ok"
	OutcomeError   = "error"   // the worker or its backend reported a failure
	OutcomeLimited = "limited" // the backend is limiting requests
	OutcomeLost    = "lost"    // the client disconnected or gave the job back
	OutcomeTimeout = "timeout" // the worker went silent or took too long
	OutcomeStopped = "stopped" // the caller left, or someone cancelled it
)

// Attempt is one run of a request on one client, as the request log keeps it. A
// request that is retried has several. It holds no text from the request or
// its answer. Durations are in milliseconds, and 0 is "not measured".
type Attempt struct {
	At        time.Time // when it ended
	RequestID string
	Number    int    // from 1
	Model     string // the one that ran
	Requested string // the name the caller used, if it was another
	Client    string // "owner/name"
	Owner     string
	KeyLabel  string
	Stream    bool
	Outcome   string
	Status    int // the error status the worker reported, if any
	Finish    string
	Running   int // jobs on the client when this one started, itself included

	QueueMS float64 // enqueue to dispatch; for a retry, earlier attempts too
	TTFTMS  float64 // dispatch to first token, streaming only
	RunMS   float64 // dispatch to end

	// Speeds are over these pairs, which are known together or not at all.
	PrefillMS     float64
	PrefillTokens int
	DecodeMS      float64
	DecodeTokens  int

	PromptTokens     int
	CachedTokens     int
	CompletionTokens int
	FromBackend      bool // the backend timed itself
}

// AliasTarget is one model an alias can resolve to, together with its preference
// tier. Lower Priority is preferred: the scheduler dispatches to the lowest tier
// that has a free slot right now, and spills to the next tier when it does not.
// Targets sharing a Priority are interchangeable, and load is spread across them
// by the usual client-quality ordering — which is why the tier must be compared
// as a value rather than by position in the target list.
type AliasTarget struct {
	Model    string `json:"model"`
	Priority int    `json:"priority"`
}

// AliasBehaviour is what an alias does to the requests sent to it, besides
// choosing their model. The zero value does nothing.
type AliasBehaviour struct {
	// Instructions go before the caller's own system prompt.
	Instructions string `json:"instructions,omitempty"`
	// Defaults are settings for callers that send none; Fixed ones replace
	// what they send. Both are keyed by OpenAI chat-completions name.
	Defaults map[string]json.RawMessage `json:"defaults,omitempty"`
	Fixed    map[string]json.RawMessage `json:"fixed,omitempty"`
	// Schema is the JSON Schema every answer has to follow. Labels is short
	// for one that allows only {"label": "<one of these>"}. At most one is set.
	Schema json.RawMessage `json:"schema,omitempty"`
	Labels []string        `json:"labels,omitempty"`
	// Check holds each answer back until it has been checked against the
	// schema. One that fails is asked for again up to Retries times.
	Check   bool `json:"check,omitempty"`
	Retries int  `json:"retries,omitempty"`
}

// ClientSummary is a snapshot of an available client used by the scheduler.
// Defined here (rather than in the hub package) so the scheduler can depend
// on it via an interface without importing hub.
type ClientSummary struct {
	ID    string
	Owner string
	// Name is the client token's name, unique among its owner's.
	Name string
	// Token is the hash of the client token the connection authenticated
	// with; access management looks up the client's sharing setting by it.
	Token         string
	Models        map[string]bool
	MaxConcurrent int
	InFlight      int // slots taken: in-flight jobs plus LocalBusy
	// LocalBusy is how many slots the worker reports its local API using —
	// work for whoever sits at that machine, which share-when-idle yields to.
	LocalBusy int
	// Draining is set while the client shuts down; it takes no new jobs.
	Draining          bool
	ModelContextSizes map[string]int // n_ctx per model; 0 = unknown
	OwnerSlots        map[string]int // model → slots reserved for owner; 0/unset = fully shared
	// ModelModalities maps model name → advertised input modalities. A model
	// with no entry (or an empty list) has unknown capabilities and is never
	// excluded by the modality check.
	ModelModalities map[string][]string
	// ModelNative maps model name → the caller API formats it takes verbatim
	// (ModelInfo.Native). Absent means none.
	ModelNative map[string][]string
	// ModelSlots is ModelInfo.MaxConcurrent for the models that have one.
	ModelSlots map[string]int
	// LimitedUntil is when to try a model again whose backend answered that it
	// is limiting requests. Absent means it has not.
	LimitedUntil map[string]time.Time
}

// SlotsFor is how many jobs of one model the client can run at once.
func (c ClientSummary) SlotsFor(model string) int {
	if n := c.ModelSlots[model]; n > 0 {
		return min(n, c.MaxConcurrent)
	}
	return c.MaxConcurrent
}

// Limited reports whether the backend behind model on this client has lately
// said it is limiting requests, and asked for longer than has passed.
func (c ClientSummary) Limited(model string) bool {
	until, ok := c.LimitedUntil[model]
	return ok && time.Now().Before(until)
}

// Pairing is whether a requester may run on a client and on what terms,
// decided by access management (see authz.ClientPairing).
type Pairing struct {
	Allowed bool
	// OwnerSide is the client's owner, or a member of the team that owns it.
	OwnerSide bool
	// IdleOnly serves the requester only while no owner-side work runs.
	IdleOnly bool
	// Reserved is slots held back from the requester per model; "*" covers
	// models not listed.
	Reserved map[string]int
	// PerRequesterMax caps the requester's concurrent jobs on the client.
	PerRequesterMax int
}

// ReservedFor is the slots held back from the requester for model.
func (p Pairing) ReservedFor(model string) int {
	if n, ok := p.Reserved[model]; ok {
		return n
	}
	return p.Reserved["*"]
}

// JobRef is who a running job belongs to and which model it runs, for the
// scheduler's sharing limits.
type JobRef struct {
	Owner string
	Model string
}

// EstimateTokens returns an approximate token count for a request given an input
// word count and max completion tokens. Uses 4/3 tokens per word (standard LLM
// tokeniser approximation). Returns 0 when both inputs are zero.
func EstimateTokens(wordCount, maxTokens int) int {
	return wordCount*4/3 + maxTokens
}

// BetterRequest reports whether request a is a better dispatch choice than b.
// aOwnerMatch and bOwnerMatch indicate whether each request matches the
// preferred client owner (affinity). Ordering: affinity > priority tier > FIFO.
func BetterRequest(a, b InferenceRequest, aOwnerMatch, bOwnerMatch bool) bool {
	return Standing{aOwnerMatch, a.Priority, a.EnqueuedAt}.Before(Standing{bOwnerMatch, b.Priority, b.EnqueuedAt})
}

// Standing is all that decides a request's place in the order in which a
// client takes them.
type Standing struct {
	ownerMatch bool
	priority   Priority
	enqueuedAt time.Time
}

// StandingOf is req's standing with a client of preferOwner's.
func StandingOf(req *InferenceRequest, preferOwner string) Standing {
	return Standing{preferOwner != "" && req.Owner == preferOwner, req.Priority, req.EnqueuedAt}
}

// Ahead is s for a request counted as having arrived d earlier.
func (s Standing) Ahead(d time.Duration) Standing {
	s.enqueuedAt = s.enqueuedAt.Add(-d)
	return s
}

// Before reports whether s comes before o: owner match, then priority, then
// first come first served.
func (s Standing) Before(o Standing) bool {
	if s.ownerMatch != o.ownerMatch {
		return s.ownerMatch
	}
	if s.priority != o.priority {
		return s.priority < o.priority
	}
	return s.enqueuedAt.Before(o.enqueuedAt)
}
