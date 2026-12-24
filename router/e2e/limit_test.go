package e2e

import (
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
)

// secondWorker connects another client, under its own token, serving model.
func secondWorker(t *testing.T, s *testStack, name, model string, serve func(id string, send func(types.ChunkMsg))) *atomic.Int64 {
	t.Helper()
	raw := "token-" + name
	if err := s.State.AddClientToken(admin.ClientToken{Name: name, Owner: "bob", TokenHash: admin.HashSecret(raw), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	other := *s
	other.ClientToken = raw
	jobs := startWorker(t, &other, model, serve)
	registered := func() bool {
		return slices.ContainsFunc(s.API.Fleet.Clients(), func(c types.ClientSummary) bool { return c.Name == name })
	}
	for deadline := time.Now().Add(5 * time.Second); !registered(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not register", name)
		}
	}
	return jobs
}

// A rate-limited backend hands its requests to another client and is avoided
// until its wait is over. With nowhere else to go, the caller hears the limit.
func TestE2E_RateLimitFailsOver(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	var limitedA, limitedB atomic.Bool
	limitedA.Store(true)
	worker := func(limited *atomic.Bool) func(string, func(types.ChunkMsg)) {
		return func(id string, send func(types.ChunkMsg)) {
			if limited.Load() {
				send(types.ChunkMsg{RequestID: id, Error: "limited", ErrorStatus: 429, RetryAfter: 2, FinishReason: "final"})
				return
			}
			answer(0)(id, send)
		}
	}
	a := secondWorker(t, s, "a", "m", worker(&limitedA))
	b := secondWorker(t, s, "b", "m", worker(&limitedB))

	for i := range 8 {
		if code, body := chat(t, s, s.APIKey, `"model":"m"`); code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i, code, body)
		}
	}
	if a.Load() > 1 || b.Load() != 8 {
		t.Errorf("the limited client was asked %d times and the other %d, want at most 1 and 8", a.Load(), b.Load())
	}

	// Pinned to a limited client, or with every client limited, there is no
	// elsewhere: the caller gets the 429 at once.
	limitedA.Store(true)
	start := time.Now()
	if code, body := chat(t, s, s.APIKey, `"model":"m@bob/a"`); code != http.StatusTooManyRequests {
		t.Errorf("targeted: %d %s", code, body)
	}
	limitedB.Store(true)
	if code, body := chat(t, s, s.APIKey, `"model":"m"`); code != http.StatusTooManyRequests {
		t.Errorf("all limited: %d %s", code, body)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("being told took %v", d)
	}

	// The limit passes.
	limitedA.Store(false)
	limitedB.Store(false)
	time.Sleep(2100 * time.Millisecond)
	before := a.Load()
	for range 6 {
		chat(t, s, s.APIKey, `"model":"m@bob/a"`)
	}
	if a.Load() != before+6 {
		t.Error("the client was not used again after its limit passed")
	}
}
