package e2e

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
	"llmesh/router/internal/authz"
)

// "model@client" reaches only that client, keeps to its sharing rules, and is
// not listed.
func TestE2E_TargetClient(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	bob := addKey(t, s, "bob", 0)
	raw := "bob-gpu-token"
	hash := admin.HashSecret(raw)
	if err := s.State.AddClientToken(admin.ClientToken{Name: "gpu", Owner: "bob", TokenHash: hash, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	others := slowWorker(t, s, "m", answer(0))
	theirs := *s
	theirs.ClientToken = raw
	var fails atomic.Bool
	pinned := startWorker(t, &theirs, "m", func(id string, send func(types.ChunkMsg)) {
		if fails.Load() {
			send(types.ChunkMsg{RequestID: id, Error: "backend down", Done: true})
			return
		}
		answer(20*time.Millisecond)(id, send)
	})
	target := `"model":"m@bob/gpu"`
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		code, body := chat(t, s, bob, target)
		if code == http.StatusOK {
			if !strings.Contains(body, `"m@bob/gpu"`) {
				t.Errorf("the answer does not name the model as asked: %s", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %s", code, body)
		}
	}
	for range 4 {
		if code, body := chat(t, s, s.APIKey, target); code != http.StatusOK {
			t.Fatalf("%d %s", code, body)
		}
	}
	if pinned.Load() != 5 || others.Load() != 0 {
		t.Errorf("the client ran %d and others %d, want 5 and 0", pinned.Load(), others.Load())
	}
	if list := get(t, s, bob, "/v1/models"); strings.Contains(list, "@") {
		t.Errorf("listed: %s", list)
	}
	for _, row := range s.Stats.ByModel() {
		if strings.Contains(row.Name, "@") {
			t.Errorf("usage recorded under %q", row.Name)
		}
	}

	if err := s.State.SetClientSharing(hash, authz.Sharing{Mode: authz.SharePrivate}); err != nil {
		t.Fatal(err)
	}
	if code, body := chat(t, s, s.APIKey, target); code != http.StatusServiceUnavailable {
		t.Errorf("a private client served someone else: %d %s", code, body)
	}

	// Retries stay on the client.
	fails.Store(true)
	before := pinned.Load()
	if code, _ := chat(t, s, bob, target); code == http.StatusOK || others.Load() != 0 || pinned.Load()-before < 2 {
		t.Errorf("got %d after %d attempts on the client and %d elsewhere", code, pinned.Load()-before, others.Load())
	}
}
