package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"llmesh/pkg/types"
)

// ExtractBearer returns the Bearer token from the Authorization header.
// Returns "" if missing or malformed.
func ExtractBearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(h, "Bearer ")
}

// ExtractAPIKey returns the caller's API key: the Bearer token, or failing
// that the x-api-key header, which is how Anthropic clients send it (Claude
// Code with ANTHROPIC_API_KEY, curl examples from Anthropic's docs).
func ExtractAPIKey(r *http.Request) string {
	if k := ExtractBearer(r); k != "" {
		return k
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

func unauthorised(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprintln(w, `{"error":{"message":"invalid api key","type":"invalid_request_error"}}`)
}

func serviceUnavailable(w http.ResponseWriter, msg string) {
	b, _ := json.Marshal(msg) // includes quotes and escaping
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprintf(w, `{"error":{"message":%s,"type":"service_unavailable"}}`+"\n", b)
}

// statusOverloaded is Anthropic's non-standard "overloaded" status.
const statusOverloaded = 529

// maxRetryAfter bounds the wait a worker can ask callers for, in seconds.
const maxRetryAfter = 3600

// WorkerErrorChunk is the terminal chunk that tells a request's handler the
// worker failed it, and how to answer the caller.
//
// A backend that refused the request itself has its status and reason passed
// on, since the caller is who can fix it. One that is overloaded or limiting
// requests has its status passed on, so the caller backs off. Anything else is
// a 502 and the worker's own trouble, whose details (addresses, internals) are
// not the caller's business. That includes a 401 or 403: the credentials
// refused were the worker's, and the caller's key is fine.
func WorkerErrorChunk(msg types.ErrorMsg) types.ChunkMsg {
	chunk := types.ChunkMsg{
		Type:         "chunk",
		RequestID:    msg.RequestID,
		Done:         true,
		FinishReason: "error",
		Error:        "the worker could not complete the request",
		ErrorStatus:  http.StatusBadGateway,
	}
	switch msg.Status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, statusOverloaded:
		chunk.Error = "the model's backend is overloaded or limiting requests, try again later"
		chunk.ErrorStatus = msg.Status
		chunk.RetryAfter = min(max(msg.RetryAfter, 0), maxRetryAfter)
		return chunk
	case http.StatusUnauthorized, http.StatusForbidden:
		return chunk
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		if msg.Final {
			chunk.ErrorStatus = msg.Status
		}
	}
	if msg.Final && msg.Message != "" {
		chunk.Error = msg.Message
	}
	return chunk
}

// workerErrorType is the OpenAI error type for a failure WorkerErrorChunk
// describes.
func workerErrorType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, statusOverloaded:
		return "service_unavailable"
	default:
		return "worker_error"
	}
}

// RequeuedChunk tells a request's handler that it is queued again.
func RequeuedChunk(requestID string) types.ChunkMsg {
	return types.ChunkMsg{Type: "chunk", RequestID: requestID, Requeued: true}
}

// responsesErrorCode is the code of a Responses API response.failed event.
func responsesErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return "invalid_prompt"
	case http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	default:
		return "server_error"
	}
}

// workerError reports a request the worker failed, as its terminal chunk says.
func workerError(w http.ResponseWriter, chunk types.ChunkMsg) {
	status := chunk.ErrorStatus
	if status == 0 { // a failure of the router's own, not a worker's answer
		status = http.StatusBadGateway
	}
	b, _ := json.Marshal(chunk.Error)
	w.Header().Set("Content-Type", "application/json")
	if chunk.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(chunk.RetryAfter))
	}
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"message":%s,"type":%q}}`+"\n", b, workerErrorType(status))
}

// writeTracker notes whether any of a response has been written, after which
// its status is settled.
type writeTracker struct {
	http.ResponseWriter
	wrote bool
}

func (t *writeTracker) Write(b []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(b)
}

func (t *writeTracker) WriteString(s string) (int, error) {
	t.wrote = true
	return io.WriteString(t.ResponseWriter, s)
}

// writeError writes an error in OpenAI's shape. code is optional.
func writeError(w http.ResponseWriter, status int, typ, code, msg string) {
	e := map[string]any{"message": msg, "type": typ}
	if code != "" {
		e["code"] = code
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": e})
}

func internalError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprintln(w, `{"error":{"message":"internal error","type":"server_error"}}`)
}

func badRequest(w http.ResponseWriter, msg string) {
	b, _ := json.Marshal(msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, `{"error":{"message":%s,"type":"invalid_request_error"}}`+"\n", b)
}
