// Package upstream holds what the two workers, llmesh-client and llmesh-shim,
// share for talking to an HTTP model server.
package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"llmesh/pkg/types"
)

// statusOverloaded is Anthropic's non-standard "overloaded" status.
const statusOverloaded = 529

// Error is an error answer from a model server, with the reason it gave.
type Error struct {
	Server     string // what to call the server in the message
	Status     int
	Message    string
	RetryAfter int // seconds the server asked callers to wait; 0 if it did not say
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s returned %d", e.Server, e.Status)
	}
	return fmt.Sprintf("%s returned %d: %s", e.Server, e.Status, e.Message)
}

// Final reports whether retrying the request at once would be refused the
// same way: the server rejected the request itself (malformed, or more than
// it can take), or is limiting requests, where three attempts in a row only
// add to the load and the caller is better placed to wait. An auth or
// availability failure is this worker's own and is worth trying elsewhere.
func (e *Error) Final() bool {
	switch e.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return e.limited()
}

func (e *Error) limited() bool {
	return e.Status == http.StatusTooManyRequests || e.Status == statusOverloaded
}

// maxErrorBody bounds how much of an error response is read for its reason.
const maxErrorBody = 4 << 10

// ReadError reads the reason from an error response: the
// {"error":{"message":…}} of the OpenAI and Anthropic APIs and llama.cpp, the
// {"error":"…"} or {"message":"…"} other servers use, or failing those the
// start of the body as text.
func ReadError(server string, resp *http.Response) *Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	e := &Error{Server: server, Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	e.Message = reason(body)
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
	}
	if len(e.Message) > 500 {
		e.Message = strings.ToValidUTF8(e.Message[:500], "") + "…"
	}
	return e
}

func reason(body []byte) string {
	var shaped struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &shaped) != nil {
		return ""
	}
	var nested struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(shaped.Error, &nested) == nil && nested.Message != "" {
		return nested.Message
	}
	var flat string
	if json.Unmarshal(shaped.Error, &flat) == nil && flat != "" {
		return flat
	}
	return shaped.Message
}

// retryAfter reads a Retry-After header, in seconds or as a date.
func retryAfter(v string) int {
	if n, err := strconv.Atoi(v); err == nil {
		return max(n, 0)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(int(time.Until(t).Seconds()+0.5), 0)
	}
	return 0
}

// ErrorMsg is the message that reports err to the router for a job.
func ErrorMsg(requestID string, err error) types.ErrorMsg {
	msg := types.ErrorMsg{Type: "error", RequestID: requestID, Message: err.Error()}
	var e *Error
	if errors.As(err, &e) {
		msg.Status, msg.RetryAfter, msg.Final = e.Status, e.RetryAfter, e.Final()
		if e.limited() {
			// The caller may be shown a final error's message, and what a
			// rate-limited API says names the account it limited.
			msg.Message = fmt.Sprintf("%s is limiting requests (%d)", e.Server, e.Status)
		}
	}
	return msg
}
