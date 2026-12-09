package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// anthropicErrors rewrites error responses on the Anthropic endpoints into
// Anthropic's shape, {"type":"error","error":{"type":...,"message":...}},
// with the error type the Anthropic SDKs map to their exception classes.
// Every error site in the handler writes OpenAI's shape; wrapping the writer
// converts them all in one place instead of teaching each one two formats.
//
// Only a response whose status is an error is held back and rewritten. A
// success, including an event stream, passes straight through and keeps
// flushing as it goes; errors inside a stream are already sent in
// Anthropic's form by the streamer.
type anthropicErrors struct {
	http.ResponseWriter
	status int // set once an error status is written
	body   bytes.Buffer
}

func (e *anthropicErrors) WriteHeader(code int) {
	if code >= 400 {
		e.status = code
		return
	}
	e.ResponseWriter.WriteHeader(code)
}

func (e *anthropicErrors) Write(b []byte) (int, error) {
	if e.status != 0 {
		return e.body.Write(b)
	}
	return e.ResponseWriter.Write(b)
}

func (e *anthropicErrors) Flush() {
	if e.status != 0 {
		return
	}
	if f, ok := e.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (e *anthropicErrors) Unwrap() http.ResponseWriter { return e.ResponseWriter }

// finish writes the held-back error, if there was one.
func (e *anthropicErrors) finish() {
	if e.status == 0 {
		return
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	message := strings.TrimSpace(e.body.String())
	if json.Unmarshal(e.body.Bytes(), &parsed) == nil && parsed.Error.Message != "" {
		message = parsed.Error.Message
	}
	if message == "" {
		message = http.StatusText(e.status)
	}
	b, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": anthropicErrorType(e.status), "message": message},
	})
	e.ResponseWriter.Header().Set("Content-Type", "application/json")
	e.ResponseWriter.Header().Del("Content-Length")
	e.ResponseWriter.WriteHeader(e.status)
	e.ResponseWriter.Write(append(b, '\n'))
}

// anthropicErrorType is the Anthropic error type for an HTTP status.
func anthropicErrorType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusMethodNotAllowed:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

// withAnthropicErrors runs serve with error responses in Anthropic's shape.
func withAnthropicErrors(w http.ResponseWriter, serve func(http.ResponseWriter)) {
	ew := &anthropicErrors{ResponseWriter: w}
	serve(ew)
	ew.finish()
}
