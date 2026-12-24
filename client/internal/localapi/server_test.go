package localapi

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	clientPkg "llmesh/client"
	"llmesh/client/internal/stats"
	"llmesh/pkg/wsclient"
)

func newTestServer(token string) *Server {
	cfg := &clientPkg.Config{
		LocalAPIToken: token,
		Models:        []clientPkg.ModelConfig{{Name: "m", Endpoint: "http://127.0.0.1:1"}},
	}
	return New(cfg, nil, nil)
}

func TestHostIsAddress(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:8089":           true,
		"localhost:8089":           true,
		"LOCALHOST":                true,
		"[::1]:8089":               true,
		"::1":                      true,
		"192.168.1.20:8089":        true,
		"rebind.evil.example:8089": false,
		"evil.example":             false,
		"":                         false,
	} {
		if got := hostIsAddress(host); got != want {
			t.Errorf("hostIsAddress(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestAdmit(t *testing.T) {
	cases := []struct {
		name   string
		token  string
		host   string
		origin string
		auth   string
		want   int
	}{
		{"loopback, no token", "", "127.0.0.1:8089", "", "", http.StatusOK},
		{"LAN IP, no token", "", "192.168.1.20:8089", "", "", http.StatusOK},
		{"rebound hostname, no token", "", "rebind.evil.example:8089", "", "", http.StatusForbidden},
		{"browser origin, no token", "", "127.0.0.1:8089", "https://evil.example", "", http.StatusForbidden},
		{"browser origin, valid token", "tok", "127.0.0.1:8089", "https://evil.example", "Bearer tok", http.StatusForbidden},
		{"hostname with valid token", "tok", "gpu.lan:8089", "", "Bearer tok", http.StatusOK},
		{"hostname with wrong token", "tok", "gpu.lan:8089", "", "Bearer nope", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(tc.token)
			r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			s.handleModels(w, r)
			if w.Code != tc.want {
				t.Errorf("status = %d, want %d (body %s)", w.Code, tc.want, w.Body)
			}
		})
	}
}

func TestChatCompletionsRequiresJSON(t *testing.T) {
	s := newTestServer("")
	body := `{"model":"m","messages":[]}`
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Host = "127.0.0.1:8089"
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		w := httptest.NewRecorder()
		s.handleChatCompletions(w, r)
		if w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q: status = %d, want %d", ct, w.Code, http.StatusUnsupportedMediaType)
		}
	}
}

func startLocal(t *testing.T, endpoint string) (url string, cancel context.CancelFunc, done chan struct{}) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	pool := wsclient.New("ws://unused", "t", 0, "", stats.New(), nil, nil, nil).Pool()
	pool.Init(1)
	s := New(&clientPkg.Config{Models: []clientPkg.ModelConfig{{Name: "m", Endpoint: endpoint}}}, stats.New(), pool)
	s.SetDrain(5*time.Second, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() { s.Run(ctx, addr); close(done) }()
	t.Cleanup(cancel)
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return "http://" + addr, cancel, done
}

// The endpoint's path prefix applies to local requests as to router jobs, and
// shutdown waits for a request in flight.
func TestLocalRequestPathAndDrain(t *testing.T) {
	path := make(chan string, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path <- r.URL.Path
		<-release
		io.WriteString(w, `{"ok":true}`)
	}))
	defer backend.Close()
	url, cancel, done := startLocal(t, backend.URL+"/llama/")

	body := make(chan string, 1)
	go func() {
		resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
		if err != nil {
			body <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		body <- string(b)
	}()
	if got := <-path; got != "/llama/v1/chat/completions" {
		t.Errorf("backend path = %q", got)
	}
	cancel()
	select {
	case <-done:
		t.Error("Run returned with a request in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if got := <-body; got != `{"ok":true}` {
		t.Errorf("response cut off by shutdown: %q", got)
	}
	<-done
}
