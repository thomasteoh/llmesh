package llamacpp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

const (
	// idleTimeout is the maximum gap between tokens once streaming has started.
	// Fires only after the first content token — before that, health checks
	// (healthCheckInterval) detect a hung llamacpp process instead.
	idleTimeout = 5 * time.Minute

	// healthCheckTimeout is the per-probe deadline for /health requests.
	healthCheckTimeout = 10 * time.Second

	// healthCheckFailures is how many probes in a row must fail before the
	// inference is abandoned. A box saturated by a long prefill can miss a
	// single 10-second probe without being hung, and treating that as fatal
	// killed exactly the large-context requests this timeout exists to protect.
	healthCheckFailures = 3
)

// healthCheckInterval is how often to probe /health while waiting for the
// first token, or for a non-streamed reply. Detects a crashed or hung llamacpp
// that would otherwise hold the request until the router gave up. A variable
// for tests.
var healthCheckInterval = 30 * time.Second

// ErrBackendHung is returned when the backend stopped answering health checks
// while a request was waiting on it.
var ErrBackendHung = errors.New("llama.cpp stopped answering health checks")

// Chunk is one unit of streamed output handed to a ChunkCallback.
type Chunk struct {
	Delta          string
	ReasoningDelta string
	ToolCallsDelta json.RawMessage
	Done           bool
	FinishReason   string
	Usage          *types.UsageInfo
}

// ChunkCallback is called for each token chunk received from llama.cpp.
// Done=true signals the end of the stream. Usage is non-nil on the final call.
type ChunkCallback func(Chunk)

// Client is an OpenAI-compatible HTTP client for a llama.cpp server.
type Client struct {
	endpoint   string
	httpClient *http.Client
	// header holds extra headers (bearer api_key and/or custom headers) applied
	// to every request. nil when the endpoint needs no authentication.
	header http.Header
}

// New creates a client for the given endpoint. header, when non-nil, is applied
// to every request (e.g. Authorization for an authenticated backend); pass nil
// for an unauthenticated endpoint.
func New(endpoint string, header http.Header) *Client {
	return &Client{
		endpoint:   endpoint,
		httpClient: &http.Client{},
		header:     header,
	}
}

// applyHeaders copies the client's configured headers onto req.
func (c *Client) applyHeaders(req *http.Request) {
	for k, vs := range c.header {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type inferRequest struct {
	Model         string          `json:"model"`
	Messages      []types.Message `json:"messages"`
	MaxTokens     int             `json:"max_tokens,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	Stop          []string        `json:"stop,omitempty"`
	Stream        bool            `json:"stream"`
	Tools         json.RawMessage `json:"tools,omitempty"`
	ToolChoice    json.RawMessage `json:"tool_choice,omitempty"`
	ChatTemplate  string          `json:"chat_template,omitempty"`
	StreamOptions *streamOptions  `json:"stream_options,omitempty"`
	CachePrompt   bool            `json:"cache_prompt"`
}

// withParams marshals body with the request's extra settings added at the top
// level. A setting never replaces a field body already has, so the worker's
// own choices (chat_template, cache_prompt, stream_options) always stand.
func withParams(body inferRequest, params map[string]json.RawMessage) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil || len(params) == 0 {
		return data, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	for k, v := range params {
		if _, set := m[k]; !set {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

type inferUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		// cached_tokens is the OpenAI-compatible field for prompt tokens served
		// from a warm cache. llama.cpp reports it when cache_prompt hits;
		// ds4 and other prefix-caching backends report it here too.
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// inferTimings is llama.cpp's `timings` object. It sits beside `usage` (or, when
// streaming, on a late chunk) rather than inside it, so it is decoded separately
// and merged in by the caller. Only the four fields the router needs are read.
type inferTimings struct {
	PromptN     int     `json:"prompt_n"`
	PromptMS    float64 `json:"prompt_ms"`
	PredictedN  int     `json:"predicted_n"`
	PredictedMS float64 `json:"predicted_ms"`
}

// toTimings maps the backend timings object onto the internal type, returning nil
// when absent or all-zero so downstream code can treat nil as "not reported".
func (t *inferTimings) toTimings() *types.Timings {
	if t == nil {
		return nil
	}
	out := &types.Timings{
		PromptN:     t.PromptN,
		PromptMS:    t.PromptMS,
		PredictedN:  t.PredictedN,
		PredictedMS: t.PredictedMS,
	}
	if !out.Usable() {
		return nil
	}
	return out
}

// toUsageInfo maps a backend usage object onto the internal UsageInfo, carrying
// the cached-token count through when the backend reported one. Returns nil for
// a nil receiver so callers can pass it straight through.
func (u *inferUsage) toUsageInfo() *types.UsageInfo {
	if u == nil {
		return nil
	}
	return &types.UsageInfo{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
		CacheReadTokens:  u.PromptTokensDetails.CachedTokens,
	}
}

// attachTimings hangs timings off usage so both reach the router on the final
// chunk.
//
// A nil usage is returned untouched, dropping the timings. Downstream, nil usage
// is the signal that the backend reported no token counts: the translate layer
// omits the usage object entirely, and the router skips usage accounting. A bare
// UsageInfo synthesised just to carry timings would defeat both — publishing
// `"usage":{"prompt_tokens":0,...}` to callers and booking a zero-token request
// into the usage table. Timings alone are not worth that, and a backend that
// reports them without usage is a truncated stream rather than a normal reply.
func attachTimings(usage *types.UsageInfo, t *types.Timings) *types.UsageInfo {
	if usage == nil || t == nil {
		return usage
	}
	usage.Timings = t
	return usage
}

type inferChunkDelta struct {
	Content   string          `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
	// ReasoningContent is llama.cpp's field for thinking emitted separately
	// from the answer. Under a --reasoning-format that parses it out, a
	// reasoning model fills this and leaves Content empty until it starts
	// answering, so a reader that only watches Content sees nothing at all
	// for what can be several minutes of real work on slow hardware.
	ReasoningContent string `json:"reasoning_content"`
}

type inferChunk struct {
	Choices []struct {
		Delta        inferChunkDelta `json:"delta"`
		FinishReason *string         `json:"finish_reason"`
	} `json:"choices"`
	Usage   *inferUsage   `json:"usage"`
	Timings *inferTimings `json:"timings"`
}

// Props holds capability information returned by the llama.cpp /props endpoint.
type Props struct {
	NCtx       int // n_ctx: context window of one slot, in tokens
	NCtxTrain  int // n_ctx_train: model's training context length
	TotalSlots int // total_slots: parallel inference slots (--parallel flag)
	// Modalities lists non-text input types the backend reported it accepts
	// (from the /props "modalities" object), e.g. "vision", "audio". Nil when
	// the endpoint did not report modalities (older servers) — capability is
	// then treated as unknown by the router.
	Modalities []string
}

// BackendError is a non-200 answer from the backend, with the reason it gave.
type BackendError struct {
	Status  int
	Message string
}

func (e *BackendError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("llama.cpp returned %d", e.Status)
	}
	return fmt.Sprintf("llama.cpp returned %d: %s", e.Status, e.Message)
}

// Final reports whether the backend rejected the request itself — malformed,
// or more than it can take — so that another attempt, here or on another
// worker running the same backend, would be refused the same way. An auth or
// availability failure is this worker's own and is worth retrying elsewhere.
func (e *BackendError) Final() bool {
	switch e.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// maxErrorBody bounds how much of an error response is read for its reason.
const maxErrorBody = 4 << 10

// backendError reads the reason from an error response: llama.cpp's
// {"error":{"message":…}}, the {"error":"…"} or {"message":"…"} other servers
// use, or failing those the start of the body as text.
func backendError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	e := &BackendError{Status: resp.StatusCode}
	var shaped struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &shaped) == nil {
		var nested struct {
			Message string `json:"message"`
		}
		var flat string
		switch {
		case json.Unmarshal(shaped.Error, &nested) == nil && nested.Message != "":
			e.Message = nested.Message
		case json.Unmarshal(shaped.Error, &flat) == nil && flat != "":
			e.Message = flat
		case shaped.Message != "":
			e.Message = shaped.Message
		}
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
	}
	if len(e.Message) > 500 {
		e.Message = e.Message[:500] + "…"
	}
	return e
}

// Ready reports whether the backend is up and has its model loaded. llama.cpp
// answers /health with 503 while loading; a server without /health (404) is
// taken as ready, since it answered at all.
func (c *Client) Ready(ctx context.Context) bool {
	hctx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, upstream.JoinURL(c.endpoint, "/health"), nil)
	if err != nil {
		return false
	}
	c.applyHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode != http.StatusServiceUnavailable
}

// ModelEntry is one model listed by /v1/models.
type ModelEntry struct {
	ID        string
	NCtx      int // context window, when the server reports one; 0 = unknown
	NCtxTrain int // training context length, when reported; 0 = unknown
}

// ProbeModels fetches /v1/models. Besides names, servers report a context
// window there in different ways: llama.cpp in meta.n_ctx (and n_ctx_train),
// vLLM in max_model_len, some gateways in context_length. Others, such as
// MLX's server, report none. ok is false when the list could not be read.
func (c *Client) ProbeModels(ctx context.Context) (models []ModelEntry, ok bool) {
	var out struct {
		Data []struct {
			ID   string `json:"id"`
			Meta struct {
				NCtx      int `json:"n_ctx"`
				NCtxTrain int `json:"n_ctx_train"`
			} `json:"meta"`
			MaxModelLen   int `json:"max_model_len"`
			ContextLength int `json:"context_length"`
		} `json:"data"`
	}
	if found, err := c.getJSON(ctx, "/v1/models", &out); err != nil || !found {
		return nil, false
	}
	for _, m := range out.Data {
		models = append(models, ModelEntry{
			ID:        m.ID,
			NCtx:      firstPositive(m.Meta.NCtx, m.MaxModelLen, m.ContextLength),
			NCtxTrain: m.Meta.NCtxTrain,
		})
	}
	return models, true
}

// ProbeProps fetches llama.cpp's /props and returns capability information.
// A server without the endpoint gives zero-value Props; err is set only when
// the answer is not known, because the server did not give a usable one.
func (c *Client) ProbeProps(ctx context.Context) (Props, error) {
	var p struct {
		// llama.cpp reports n_ctx, per slot, inside
		// default_generation_settings. The top-level fields are what other
		// servers imitating the endpoint send.
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		NCtx       int             `json:"n_ctx"`
		NCtxTrain  int             `json:"n_ctx_train"`
		TotalSlots int             `json:"total_slots"`
		Modalities json.RawMessage `json:"modalities"`
	}
	if found, err := c.getJSON(ctx, "/props", &p); err != nil || !found {
		return Props{}, err
	}
	// The "modalities" object is present only on servers that report capability.
	// Its presence marks capability as "known" (always include the text
	// sentinel); absence leaves Modalities nil so the router treats it as
	// unknown and never excludes this backend.
	var modalities []string
	if len(p.Modalities) > 0 && string(p.Modalities) != "null" {
		modalities = append(modalities, types.ModalityText)
		var mo struct {
			Vision bool `json:"vision"`
			Audio  bool `json:"audio"`
		}
		if json.Unmarshal(p.Modalities, &mo) == nil {
			if mo.Vision {
				modalities = append(modalities, types.ModalityVision)
			}
			if mo.Audio {
				modalities = append(modalities, types.ModalityAudio)
			}
		}
	}
	return Props{
		NCtx:       firstPositive(p.DefaultGenerationSettings.NCtx, p.NCtx),
		NCtxTrain:  p.NCtxTrain,
		TotalSlots: p.TotalSlots,
		Modalities: modalities,
	}, nil
}

func firstPositive(ns ...int) int {
	for _, n := range ns {
		if n > 0 {
			return n
		}
	}
	return 0
}

// getJSON decodes the JSON answer to GET path into out. found is false when
// the server answered that it has no such thing (a 4xx, or a body that is not
// the JSON expected); err is set when it gave no answer to rely on.
func (c *Client) getJSON(ctx context.Context, path string, out any) (found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.JoinURL(c.endpoint, path), nil)
	if err != nil {
		return false, err
	}
	c.applyHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return false, fmt.Errorf("%s returned %d", path, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody))
	if err != nil {
		return false, err
	}
	return json.Unmarshal(body, out) == nil, nil
}

// maxProbeBody bounds a probe's answer. /props carries the chat template and
// a multi-model server's list can be long, but neither nears this.
const maxProbeBody = 4 << 20

// Infer sends the request to llama.cpp and calls cb for each chunk.
// If req.Stream is false, cb is called once with the full content and done=true.
// chatTemplate is sent as chat_template, for backends that take one per request; pass "" for none.
func (c *Client) Infer(ctx context.Context, req types.InferenceRequest, chatTemplate string, cb ChunkCallback) error {
	body := inferRequest{
		Model:        req.Model,
		Messages:     req.Messages,
		MaxTokens:    req.MaxTokens,
		Temperature:  req.Temperature,
		TopP:         req.TopP,
		Stop:         req.Stop,
		Stream:       req.Stream,
		Tools:        req.Tools,
		ToolChoice:   req.ToolChoice,
		ChatTemplate: chatTemplate,
		CachePrompt:  true,
	}
	if req.Stream {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	data, err := withParams(body, req.Params)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	// inferCtx is a child of ctx so we can cancel just this HTTP request on
	// idle timeout without disturbing the caller's context.
	inferCtx, inferCancel := context.WithCancel(ctx)
	defer inferCancel()

	httpReq, err := http.NewRequestWithContext(inferCtx, http.MethodPost, upstream.JoinURL(c.endpoint, "/v1/chat/completions"), bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyHeaders(httpReq)

	// Watch /health until output starts. For a stream that is the first
	// content token, which readStream signals by closing firstToken; a
	// non-streamed reply arrives whole, so it is watched until it does.
	// Started before the request, since llama.cpp sends nothing — not even
	// headers — for a non-streamed request until it has finished.
	firstToken := make(chan struct{})
	var hung atomic.Bool
	go c.watchHealth(inferCtx, func() {
		hung.Store(true)
		inferCancel()
	}, firstToken, healthCheckInterval)
	orHung := func(err error) error {
		if err != nil && hung.Load() {
			return ErrBackendHung
		}
		return err
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return orHung(fmt.Errorf("http: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return backendError(resp)
	}

	if req.Stream {
		return orHung(c.readStream(inferCtx, inferCancel, resp, cb, firstToken))
	}
	return orHung(c.readBatch(resp, cb))
}

// watchHealth polls /health every interval until firstToken is closed (first
// content token received) or ctx is done. It calls cancel to abort the
// in-flight inference once healthCheckFailures probes have failed in a row.
func (c *Client) watchHealth(ctx context.Context, cancel context.CancelFunc, firstToken <-chan struct{}, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ticker.C:
			// Guard against a race where ticker fires as ctx is being cancelled.
			if ctx.Err() != nil {
				return
			}
			if err := c.checkHealth(ctx); err != nil {
				failures++
				if failures < healthCheckFailures {
					continue
				}
				cancel()
				return
			}
			failures = 0
		case <-firstToken:
			return
		case <-ctx.Done():
			return
		}
	}
}

// checkHealth probes the llamacpp /health endpoint with a short deadline.
// Any HTTP response (including 503 "loading model") means the process is alive.
// A connection error or timeout means it is hung or crashed.
func (c *Client) checkHealth(ctx context.Context) error {
	hctx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, upstream.JoinURL(c.endpoint, "/health"), nil)
	if err != nil {
		return err
	}
	c.applyHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

type scanLine struct {
	text string
	err  error
}

func (c *Client) readStream(ctx context.Context, cancel context.CancelFunc, resp *http.Response, cb ChunkCallback, firstToken chan<- struct{}) error {
	lines := make(chan scanLine, 8)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024) // 1 MB max line
		for scanner.Scan() {
			select {
			case lines <- scanLine{text: scanner.Text()}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			select {
			case lines <- scanLine{err: err}:
			case <-ctx.Done():
			}
		}
	}()

	// With include_usage:true, llama.cpp sends the usage-only chunk AFTER the
	// finish_reason chunk, then [DONE]. We must not fire done=true until [DONE]
	// so we can collect the usage first.
	var pendingUsage *types.UsageInfo
	// pendingTimings tracks the most recent `timings` object seen. llama.cpp
	// puts it on the last chunk without being asked. It is not asked for more:
	// timings_per_token would add running totals to every chunk, for each
	// token to be encoded and parsed here, and only the last set is used.
	var pendingTimings *types.Timings
	var finishReason string
	firstContent := false

	// Idle timer: only active after first content token. Before that, watchHealth
	// detects a hung llamacpp process via /health polling.
	idleTimer := time.NewTimer(0)
	idleTimer.Stop()
	defer idleTimer.Stop()

	for {
		select {
		case result, ok := <-lines:
			if !ok {
				// Scanner goroutine exited (EOF or ctx cancelled).
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// EOF without [DONE]. If we at least saw a finish_reason the
				// response is complete enough to close out; otherwise it was
				// truncated and must surface as an error, not a success.
				if finishReason == "" {
					return fmt.Errorf("llama.cpp stream ended before completion")
				}
				cb(Chunk{Done: true, FinishReason: finishReason, Usage: attachTimings(pendingUsage, pendingTimings)})
				return nil
			}
			if result.err != nil {
				return fmt.Errorf("stream read: %w", result.err)
			}

			line := result.text
			if !strings.HasPrefix(line, "data: ") {
				// Skip blank SSE separators and comment lines — do NOT reset
				// the idle timer; only actual data: lines prove the stream is alive.
				continue
			}
			// Reset idle timer on every data: line (not blank separators).
			if firstContent {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleTimeout)
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				cb(Chunk{Done: true, FinishReason: finishReason, Usage: attachTimings(pendingUsage, pendingTimings)})
				// Drain remaining lines so the scanner goroutine can exit.
				for range lines {
				}
				return nil
			}
			var chunk inferChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				continue
			}
			// Stash usage from any chunk that carries it (usage-only chunk has no choices).
			if chunk.Usage != nil {
				pendingUsage = chunk.Usage.toUsageInfo()
			}
			// Likewise for timings, which arrive on their own cadence — keep the
			// latest usable set rather than letting a later partial one clear it.
			if t := chunk.Timings.toTimings(); t != nil {
				pendingTimings = t
			}
			if len(chunk.Choices) == 0 {
				continue
			}
			choice := chunk.Choices[0]
			// Accumulate finish_reason but do NOT fire done yet — wait for [DONE].
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finishReason = *choice.FinishReason
			}
			delta := choice.Delta
			// Reasoning text counts as output: it proves generation has begun,
			// and for a thinking model it is most of what the model produces.
			if delta.Content != "" || delta.ReasoningContent != "" || len(delta.ToolCalls) > 0 {
				if !firstContent {
					firstContent = true
					close(firstToken) // stop health-check polling
					idleTimer.Reset(idleTimeout)
				}
				cb(Chunk{
					Delta:          delta.Content,
					ReasoningDelta: delta.ReasoningContent,
					ToolCallsDelta: delta.ToolCalls,
				})
			}

		case <-idleTimer.C:
			cancel()
			return fmt.Errorf("stream stalled: no token for %v", idleTimeout)

		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *Client) readBatch(resp *http.Response, cb ChunkCallback) error {
	var result struct {
		Choices []struct {
			Message struct {
				Content          string          `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage   *inferUsage   `json:"usage"`
		Timings *inferTimings `json:"timings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode batch: %w", err)
	}
	// No choices means llama.cpp returned an error-shaped or empty body. Returning
	// nil here would leave the worker sending neither a done chunk nor an error,
	// stranding the router until its activity timeout.
	if len(result.Choices) == 0 {
		return fmt.Errorf("llama.cpp batch response had no choices")
	}
	choice := result.Choices[0]
	// Non-streaming is where backend timings matter most: the router sees a single
	// chunk at the end, so without these it cannot separate prefill from decode.
	usage := attachTimings(result.Usage.toUsageInfo(), result.Timings.toTimings())
	cb(Chunk{
		Delta:          choice.Message.Content,
		ReasoningDelta: choice.Message.ReasoningContent,
		ToolCallsDelta: choice.Message.ToolCalls,
		Done:           true,
		FinishReason:   choice.FinishReason,
		Usage:          usage,
	})
	return nil
}
