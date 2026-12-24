package upstream

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestErrorMsg(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body       string
		retryAfter string
		message    string
		final      bool
		wait       int
	}{
		{400, `{"error":{"message":"bad schema"}}`, "", "api returned 400: bad schema", true, 0},
		{413, `{"type":"error","error":{"type":"request_too_large","message":"too big"}}`, "", "api returned 413: too big", true, 0},
		{429, `{"error":{"message":"limit reached for org-123"}}`, "20", "api is limiting requests (429)", true, 20},
		{529, `{"error":{"message":"Overloaded"}}`, "", "api is limiting requests (529)", true, 0},
		{401, `{"error":"bad key"}`, "", "api returned 401: bad key", false, 0},
		{503, `Loading model`, "-1", "api returned 503: Loading model", false, 0},
	} {
		h := http.Header{}
		h.Set("Retry-After", tc.retryAfter)
		err := ReadError("api", &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))})
		msg := ErrorMsg("r1", fmt.Errorf("wrapped: %w", err))
		msg.Message = strings.TrimPrefix(msg.Message, "wrapped: ")
		if msg.Type != "error" || msg.RequestID != "r1" || msg.Status != tc.status || msg.Message != tc.message || msg.Final != tc.final || msg.RetryAfter != tc.wait {
			t.Errorf("%d: got %+v", tc.status, msg)
		}
	}
	if msg := ErrorMsg("r1", errors.New("connection refused")); msg.Final || msg.Status != 0 || msg.Message != "connection refused" {
		t.Errorf("plain error: got %+v", msg)
	}
	if n := retryAfter(time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)); n < 28 || n > 31 {
		t.Errorf("Retry-After as a date: got %d", n)
	}
}
