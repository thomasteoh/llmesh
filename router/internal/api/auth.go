package api

import (
	"encoding/json"
	"fmt"
	"net/http"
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

// WorkerErrorChunk is the terminal chunk that tells a request's handler the
// worker failed it. A final error is the backend rejecting the request
// itself, and its reason is what the caller needs to fix it; anything else is
// the worker's own trouble, whose details (addresses, internals) are not the
// caller's business.
func WorkerErrorChunk(msg types.ErrorMsg) types.ChunkMsg {
	reason := "the worker could not complete the request"
	if msg.Final && msg.Message != "" {
		reason = msg.Message
	}
	return types.ChunkMsg{
		Type:         "chunk",
		RequestID:    msg.RequestID,
		Done:         true,
		FinishReason: "error",
		Error:        reason,
	}
}

// RequeuedChunk tells a request's handler that it is queued again.
func RequeuedChunk(requestID string) types.ChunkMsg {
	return types.ChunkMsg{Type: "chunk", RequestID: requestID, Requeued: true}
}

// workerError reports a request the worker failed, with the reason it gave.
func workerError(w http.ResponseWriter, msg string) {
	b, _ := json.Marshal(msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	fmt.Fprintf(w, `{"error":{"message":%s,"type":"worker_error"}}`+"\n", b)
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
