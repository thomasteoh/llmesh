package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	clientPkg "llmesh/client"
	"llmesh/client/internal/health"
)

// fakeBackend answers like llama.cpp, with /health switchable.
func fakeBackend(t *testing.T, healthy *atomic.Bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if !healthy.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(`{"status":"ok"}`))
		case "/v1/models":
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "fake-7b"}}})
		case "/props":
			w.Write([]byte(`{"default_generation_settings":{"n_ctx":8192},"total_slots":2}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func names(p *clientModelProvider) []string {
	ms, _ := p.Models(context.Background())
	var out []string
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return out
}

func TestProviderTracksBackendHealth(t *testing.T) {
	var healthy atomic.Bool
	url := fakeBackend(t, &healthy)
	br := health.NewBreaker(nil)
	p := &clientModelProvider{cfg: &clientPkg.Config{Models: []clientPkg.ModelConfig{{Endpoint: url}}},
		breaker: br, backends: map[int]*backendState{}}

	if got := names(p); len(got) != 0 {
		t.Fatalf("a backend still loading was advertised: %v", got)
	}
	healthy.Store(true)
	if got := names(p); len(got) != 1 || got[0] != "fake-7b" {
		t.Fatalf("a ready backend was not advertised: %v", got)
	}

	// One or two missed checks are tolerated; the third withdraws it.
	healthy.Store(false)
	for i := 1; i < downAfter; i++ {
		if got := names(p); len(got) != 1 {
			t.Fatalf("withdrawn after %d missed check(s)", i)
		}
	}
	if got := names(p); len(got) != 0 {
		t.Fatalf("still advertised after %d missed checks: %v", downAfter, got)
	}
	healthy.Store(true)
	if got := names(p); len(got) != 1 {
		t.Fatal("not advertised again once healthy")
	}

	// A backend busy with requests is not withdrawn for missing checks.
	br.Start("fake-7b")
	healthy.Store(false)
	for i := 0; i < downAfter+2; i++ {
		if got := names(p); len(got) != 1 {
			t.Fatal("withdrawn while serving requests")
		}
	}
	br.Done("fake-7b")
	healthy.Store(true)

	// A model the breaker has tripped is not advertised.
	for i := 0; i < health.TripAfter; i++ {
		br.Failure("fake-7b", "")
	}
	if got := names(p); len(got) != 0 {
		t.Fatalf("a tripped model was advertised: %v", got)
	}
}

func provider(models ...clientPkg.ModelConfig) *clientModelProvider {
	return &clientModelProvider{cfg: &clientPkg.Config{Models: models},
		breaker: health.NewBreaker(nil), backends: map[int]*backendState{}}
}

func TestProviderReportsContextSize(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	url := fakeBackend(t, &healthy)

	if ms, _ := provider(clientPkg.ModelConfig{Endpoint: url}).Models(context.Background()); ms[0].ContextSize != 8192 {
		t.Errorf("detected context size = %d, want 8192", ms[0].ContextSize)
	}
	if ms, _ := provider(clientPkg.ModelConfig{Endpoint: url, ContextSize: 4096}).Models(context.Background()); ms[0].ContextSize != 4096 {
		t.Errorf("configured context size = %d, want 4096", ms[0].ContextSize)
	}

	// No /props, and the context size only in /v1/models.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"org/m","max_model_len":40960}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	if ms, _ := provider(clientPkg.ModelConfig{Name: "mine", Endpoint: srv.URL}).Models(context.Background()); ms[0].ContextSize != 40960 {
		t.Errorf("context size from /v1/models = %d, want 40960", ms[0].ContextSize)
	}
}

func TestTwoModelsOnOneEndpoint(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	url := fakeBackend(t, &healthy)
	p := provider(clientPkg.ModelConfig{Name: "a", Endpoint: url}, clientPkg.ModelConfig{Name: "b", Endpoint: url})
	if _, slots := p.Models(context.Background()); slots != 2 {
		t.Errorf("slots = %d, want the backend's 2", slots)
	}
	healthy.Store(false)
	if got := names(p); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("after one missed check: %v, want [a b]", got)
	}
}

// A backend that is up but fails to describe itself once keeps what was
// known, rather than being registered with one slot and no context size.
func TestUnansweredPropsKeepsLast(t *testing.T) {
	var broken atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() && r.URL.Path != "/health" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
		case "/props":
			w.Write([]byte(`{"default_generation_settings":{"n_ctx":8192},"total_slots":3}`))
		}
	}))
	defer srv.Close()
	p := provider(clientPkg.ModelConfig{Endpoint: srv.URL})
	p.Models(context.Background())
	broken.Store(true)
	ms, slots := p.Models(context.Background())
	if len(ms) != 1 || ms[0].ContextSize != 8192 || slots != 3 {
		t.Errorf("after an unanswered probe: %+v, %d slots", ms, slots)
	}
}

// A client's total pools its endpoints' slots, so each model says how many it
// can use itself.
func TestModelSlotLimits(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	one, two := fakeBackend(t, &healthy), fakeBackend(t, &healthy)
	a, b := clientPkg.ModelConfig{Name: "a", Endpoint: one}, clientPkg.ModelConfig{Name: "b", Endpoint: two}
	limited := a
	limited.MaxConcurrent = 1
	for name, c := range map[string]struct {
		total  int
		models []clientPkg.ModelConfig
		want   []int
	}{
		"one endpoint":           {0, []clientPkg.ModelConfig{a}, []int{0}},
		"two endpoints":          {0, []clientPkg.ModelConfig{a, b}, []int{2, 2}},
		"set for a model":        {0, []clientPkg.ModelConfig{limited, b}, []int{1, 2}},
		"total set by hand":      {8, []clientPkg.ModelConfig{a, b}, []int{0, 0}},
		"both set by hand":       {8, []clientPkg.ModelConfig{limited, b}, []int{1, 0}},
		"two models, one server": {0, []clientPkg.ModelConfig{a, {Name: "b", Endpoint: one}}, []int{0, 0}},
	} {
		p := provider(c.models...)
		p.cfg.MaxConcurrent = c.total
		ms, _ := p.Models(context.Background())
		for i, m := range ms {
			if m.MaxConcurrent != c.want[i] {
				t.Errorf("%s: %s limited to %d, want %d", name, m.Name, m.MaxConcurrent, c.want[i])
			}
		}
	}
}
