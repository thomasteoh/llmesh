package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

const maxBatchOutput = 10 << 20 // 10 MiB

var _log atomic.Pointer[slog.Logger]

func init() {
	l := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	_log.Store(l)
}

// SetLogger replaces the package logger. Safe to call before serving.
func SetLogger(l *slog.Logger) { _log.Store(l) }

func logger() *slog.Logger { return _log.Load() }

// Spec is the resolved backend descriptor for a single model.
type Spec struct {
	Type       string // "http" | "command"
	URL        string
	Format     string // "openai" | "anthropic"; type=http only
	AuthType   string // "bearer" | "header" | "none"; type=http only
	AuthHeader string
	AuthValue  string
	Command    string // type=command only
	Native     bool   // format=anthropic: take Anthropic callers' bodies verbatim

	Timeout     time.Duration // limit on a whole request; 0 = defaultTimeout
	IdleTimeout time.Duration // limit on silence during a stream; 0 = defaultIdleTimeout

	MaxTokensField   string // format=openai: name of the token limit; "" picks by host
	ExtraParams      *bool  // format=openai: send settings OpenAI's API lacks; nil picks by host
	DefaultMaxTokens int    // format=anthropic: limit when the caller set none; 0 = 4096
}

// Chunk is one unit of streamed output from a backend. ToolCalls carries any
// tool-call payload (OpenAI tool_calls JSON); Usage is non-nil only on the
// final chunk, and only when the upstream provides token counts.
type Chunk struct {
	Delta string
	// Reasoning is chain-of-thought emitted separately from the answer, which
	// upstreams that expose it put in reasoning_content. It stays distinct from
	// Delta so a caller cannot mistake the model's scratchpad for its reply.
	Reasoning    string
	ToolCalls    json.RawMessage
	FinishReason string
	Done         bool
	Usage        *types.UsageInfo
	// Native is the upstream's SSE events behind this chunk, when the
	// request was sent natively (types.ChunkMsg.Native).
	Native string
}

// ChunkFunc is called for each streaming chunk. On normal completion it is
// called exactly once with Done=true; on a mid-stream failure the caller
// returns an error instead of synthesising a done chunk.
type ChunkFunc func(Chunk)

// adapterResponse is what shell command adapters write to stdout (one JSON line per chunk).
//
// Batch (stream=false):  {"content":"response text","finish_reason":"stop"}
// Streaming (stream=true): NDJSON, final line has "done":true
//
//	{"delta":"tok","done":false}
//	{"delta":"","done":true,"finish_reason":"stop","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}
type adapterResponse struct {
	Content      string           `json:"content"`
	Delta        string           `json:"delta"`
	Reasoning    string           `json:"reasoning_content,omitempty"`
	ToolCalls    json.RawMessage  `json:"tool_calls,omitempty"`
	Done         bool             `json:"done"`
	FinishReason string           `json:"finish_reason"`
	Usage        *types.UsageInfo `json:"usage,omitempty"`
}

// BatchResult is the full non-streaming response from a backend.
type BatchResult struct {
	Content      string
	Reasoning    string
	ToolCalls    json.RawMessage
	FinishReason string
	Usage        *types.UsageInfo
	// Native is the upstream's response body, when the request was sent
	// natively (types.ChunkMsg.NativeBody).
	Native json.RawMessage
}

// RunBatch executes spec for req and returns the full response.
func RunBatch(ctx context.Context, spec *Spec, req *types.InferenceRequest) (BatchResult, error) {
	switch spec.Type {
	case "http":
		return runHTTPBatch(ctx, spec, req)
	case "command":
		return runCommandBatch(ctx, spec, req)
	default:
		return BatchResult{}, fmt.Errorf("unknown backend type: %q", spec.Type)
	}
}

// RunStream executes spec for req, calling fn for each chunk.
// fn is guaranteed to be called with done=true exactly once on normal completion.
func RunStream(ctx context.Context, spec *Spec, req *types.InferenceRequest, fn ChunkFunc) error {
	switch spec.Type {
	case "http":
		return runHTTPStream(ctx, spec, req, fn)
	case "command":
		return runCommandStream(ctx, spec, req, fn)
	default:
		return fmt.Errorf("unknown backend type: %q", spec.Type)
	}
}

// ─── Command executor ─────────────────────────────────────────────────────────

// startCommand starts spec's command with req on its stdin, in a process group
// of its own. A command is run by a shell and is often a pipeline, so ending
// it means ending the group: killing only the shell leaves the rest running,
// holding stdout open and with it the job's slot.
func startCommand(ctx context.Context, spec *Spec, req *types.InferenceRequest) (cmd *exec.Cmd, stdout io.ReadCloser, stderr *bytes.Buffer, err error) {
	stdin, err := json.Marshal(req)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal request: %w", err)
	}
	cmd = exec.CommandContext(ctx, "sh", "-c", spec.Command)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr = &bytes.Buffer{}
	cmd.Stderr = stderr
	if stdout, err = cmd.StdoutPipe(); err != nil {
		return nil, nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		// A process that left the group can still hold the pipe.
		stdout.Close()
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("adapter start: %w", err)
	}
	return cmd, stdout, stderr, nil
}

// finishCommand waits for a command whose output has been read.
func finishCommand(cmd *exec.Cmd, stdout io.Reader, stderr *bytes.Buffer) error {
	io.Copy(io.Discard, stdout)
	err := cmd.Wait()
	if se := strings.TrimSpace(stderr.String()); se != "" {
		logger().Warn("backend: adapter stderr", "stderr", se)
	}
	return err
}

func runCommandBatch(ctx context.Context, spec *Spec, req *types.InferenceRequest) (BatchResult, error) {
	lim := newLimit(ctx, spec, false)
	defer lim.cancel()

	cmd, stdout, stderr, err := startCommand(lim, spec, req)
	if err != nil {
		return BatchResult{}, err
	}
	out, readErr := io.ReadAll(io.LimitReader(stdout, maxBatchOutput))
	waitErr := finishCommand(cmd, stdout, stderr)
	if waitErr != nil {
		return BatchResult{}, lim.explain(fmt.Errorf("adapter: %w", waitErr))
	}
	if readErr != nil {
		return BatchResult{}, lim.explain(fmt.Errorf("read adapter output: %w", readErr))
	}

	var resp adapterResponse
	if err := json.Unmarshal(bytes.TrimSpace(out), &resp); err != nil {
		return BatchResult{}, fmt.Errorf("adapter returned invalid JSON: %w", err)
	}
	fr := resp.FinishReason
	if fr == "" {
		fr = "stop"
	}
	c := resp.Content
	if c == "" {
		c = resp.Delta
	}
	return BatchResult{Content: c, Reasoning: resp.Reasoning, ToolCalls: resp.ToolCalls, FinishReason: fr, Usage: resp.Usage}, nil
}

func runCommandStream(ctx context.Context, spec *Spec, req *types.InferenceRequest, fn ChunkFunc) error {
	lim := newLimit(ctx, spec, true)
	defer lim.cancel()

	cmd, stdout, stderr, err := startCommand(lim, spec, req)
	if err != nil {
		return err
	}

	finishReason := "stop"
	doneEmitted := false

	scanner := upstream.NewLineScanner(lim.reader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var chunk adapterResponse
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			logger().Warn("backend: skipping unparseable line", "error", err)
			continue
		}
		if chunk.FinishReason != "" {
			finishReason = chunk.FinishReason
		}
		fn(Chunk{Delta: chunk.Delta, Reasoning: chunk.Reasoning, ToolCalls: chunk.ToolCalls, FinishReason: finishReason, Done: chunk.Done, Usage: chunk.Usage})
		if chunk.Done {
			doneEmitted = true
			break
		}
	}

	waitErr := finishCommand(cmd, stdout, stderr)
	switch {
	case doneEmitted:
		if waitErr != nil && ctx.Err() == nil {
			logger().Warn("backend: adapter exited with error after completion", "error", waitErr)
		}
		return nil
	case waitErr != nil:
		// A crashed adapter that never emitted a done chunk must surface as an
		// error, not a silently-truncated success.
		return lim.explain(fmt.Errorf("adapter exited before completing: %w", waitErr))
	case scanner.Err() != nil:
		return lim.explain(fmt.Errorf("adapter stream read error: %w", scanner.Err()))
	default:
		return lim.explain(fmt.Errorf("adapter stream ended without a done chunk"))
	}
}
