package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAnthropicErrors_PassesSuccessThrough(t *testing.T) {
	rec := httptest.NewRecorder()
	withAnthropicErrors(rec, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: ping\n\n"))
		w.(http.Flusher).Flush()
	})
	if rec.Code != 200 || rec.Body.String() != "event: ping\n\n" || !rec.Flushed {
		t.Errorf("got %d %q flushed=%v", rec.Code, rec.Body.String(), rec.Flushed)
	}
}

func TestAnthropicErrors_RewritesErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{503, `{"error":{"message":"no worker","type":"server_error"}}`, `{"error":{"message":"no worker","type":"overloaded_error"},"type":"error"}` + "\n"},
		{405, "method not allowed\n", `{"error":{"message":"method not allowed","type":"invalid_request_error"},"type":"error"}` + "\n"},
	} {
		rec := httptest.NewRecorder()
		withAnthropicErrors(rec, func(w http.ResponseWriter) {
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		})
		if rec.Code != c.status || rec.Body.String() != c.want {
			t.Errorf("%d: got %d %s", c.status, rec.Code, rec.Body.String())
		}
	}
}
