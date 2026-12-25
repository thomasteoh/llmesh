package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type noKeys struct{ APIKeyStore }

func (noKeys) ValidAPIKey(string) bool { return false }

// The logged address is the one rate limits and policies use, not whatever the
// caller put in X-Forwarded-For.
func TestLoggedAddressIsNotTheCallersClaim(t *testing.T) {
	old := apiLogger()
	defer SetLogger(old)
	for hops, want := range map[int]string{0: "192.0.2.1", 1: "198.51.100.7"} {
		var buf bytes.Buffer
		SetLogger(slog.New(slog.NewTextHandler(&buf, nil)))
		h := &Handler{Keys: noKeys{}, ProxyHops: hops}
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set("Authorization", "Bearer sk-x")
		r.Header.Set("X-Forwarded-For", "203.0.113.99, 198.51.100.7")
		h.OpenAI()(httptest.NewRecorder(), r)
		if !strings.Contains(buf.String(), "ip="+want) {
			t.Errorf("hops %d: want ip=%s in %s", hops, want, buf.String())
		}
	}
}
