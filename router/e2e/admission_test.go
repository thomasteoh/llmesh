package e2e

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
	"llmesh/router/internal/authz"
)

func addKey(t *testing.T, s *testStack, owner string, limit int) string {
	t.Helper()
	s.State.AddUser(admin.User{Username: owner, PasswordHash: "x", Role: "member"})
	key, err := admin.GenAPIKeyValue(owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.State.AddAPIKey(admin.APIKey{Label: "k", Owner: owner, Priority: "normal", MaxConcurrent: limit,
		KeyHash: admin.HashSecret(key), KeyPrefix: admin.SecretPrefix(key)}); err != nil {
		t.Fatal(err)
	}
	return key
}

func chat(t *testing.T, s *testStack, key, fields string) (int, string) {
	t.Helper()
	resp, err := apiPost(s.URL+"/v1/chat/completions", key, []byte(`{"messages":[{"role":"user","content":"hi"}],`+fields+`}`))
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func get(t *testing.T, s *testStack, key, path string) string {
	t.Helper()
	r, _ := http.NewRequest("GET", s.URL+path, nil)
	r.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func answer(after time.Duration) func(string, func(types.ChunkMsg)) {
	return func(id string, send func(types.ChunkMsg)) {
		time.Sleep(after)
		send(types.ChunkMsg{RequestID: id, Delta: "ok", Done: true, FinishReason: "stop",
			Usage: &types.UsageInfo{PromptTokens: 10, CompletionTokens: 5}})
	}
}

func TestE2E_AnyModel(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	slowWorker(t, s, "m", answer(0))
	if code, body := chat(t, s, s.APIKey, `"model":"any"`); code != http.StatusOK {
		t.Errorf("got %d %s", code, body)
	}
}

// A private client's model is neither listed for others nor accepted from
// them, rather than accepted and left in the queue until it times out.
func TestE2E_PrivateClientIsInvisibleToOthers(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	bob := addKey(t, s, "bob", 0)
	if err := s.State.SetClientSharing(admin.HashSecret(s.ClientToken), authz.Sharing{Mode: authz.SharePrivate}); err != nil {
		t.Fatal(err)
	}
	slowWorker(t, s, "m", answer(0)) // waits for the owner to see it listed
	for _, path := range []string{"/v1/models", "/v1/models/slots"} {
		if got := get(t, s, bob, path); strings.Contains(got, `"m"`) {
			t.Errorf("%s shows bob a model he cannot use: %s", path, got)
		}
	}
	start := time.Now()
	if code, body := chat(t, s, bob, `"model":"m"`); code != http.StatusServiceUnavailable {
		t.Errorf("bob got %d %s, want 503", code, body)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("refusal took %v", d)
	}
	if code, body := chat(t, s, s.APIKey, `"model":"m"`); code != http.StatusOK {
		t.Errorf("the owner got %d %s", code, body)
	}
}

// Queued requests count towards a key's limit. They used not to, so any number
// could queue behind a busy client and then run together.
func TestE2E_KeyLimitCountsQueuedRequests(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	key := addKey(t, s, "bob", 2)
	var running, most atomic.Int64
	slowWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		if n := running.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(300 * time.Millisecond)
		running.Add(-1)
		answer(0)(id, send)
	})
	var wg sync.WaitGroup
	var ok, refused atomic.Int64
	for i := range 6 {
		wg.Go(func() {
			switch code, body := chat(t, s, key, fmt.Sprintf(`"model":"m","seed":%d`, i)); code {
			case http.StatusOK:
				ok.Add(1)
			case http.StatusTooManyRequests:
				refused.Add(1)
			default:
				t.Errorf("got %d %s", code, body)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 2 || refused.Load() != 4 || most.Load() > 2 {
		t.Errorf("%d answered, %d refused, %d at once; want 2, 4, at most 2", ok.Load(), refused.Load(), most.Load())
	}
	// The slots come back.
	if code, body := chat(t, s, key, `"model":"m"`); code != http.StatusOK {
		t.Errorf("after the others finished: %d %s", code, body)
	}
}

func TestE2E_ContextLimit(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	conn := connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "m", ContextSize: 8192}})
	waitForModel(t, s.URL, s.APIKey, "m")
	go func() {
		for {
			var job types.JobMsg
			if conn.ReadJSON(&job) != nil {
				return
			}
			if job.Type == "job" {
				conn.WriteJSON(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID, Delta: "ok", Done: true, FinishReason: "stop"})
			}
		}
	}()
	// max_tokens is a ceiling on the answer, not part of the prompt.
	if code, body := chat(t, s, s.APIKey, `"model":"m","max_tokens":8192`); code != http.StatusOK {
		t.Errorf("max_tokens as large as the window: %d %s", code, body)
	}
	long := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("日本語", 10000) + `"}]}`)
	resp, err := apiPost(s.URL+"/v1/chat/completions", s.APIKey, long)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "context_length_exceeded") {
		t.Errorf("30,000 Japanese characters into 8k: %d %s", resp.StatusCode, b)
	}
}

// Identical requests run separately unless coalescing is switched on, and then
// the shared run's tokens are counted once.
func TestE2E_Coalescing(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			s := setupTestStack(t)
			defer s.Cleanup()
			if err := s.State.SetRequestOpt("reqopt.coalesce", on); err != nil {
				t.Fatal(err)
			}
			jobs := slowWorker(t, s, "m", answer(400*time.Millisecond))
			var wg sync.WaitGroup
			for range 3 {
				wg.Go(func() { chat(t, s, s.APIKey, `"model":"m","temperature":1`) })
			}
			wg.Wait()
			wantJobs := int64(3)
			if on {
				wantJobs = 1
			}
			if got := jobs.Load(); got != wantJobs {
				t.Errorf("ran %d times, want %d", got, wantJobs)
			}
			for _, row := range s.Stats.ByModel() {
				if row.Requests != 3 || row.CompletionTokens != 5*wantJobs {
					t.Errorf("counted %d requests, %d tokens; want 3 and %d", row.Requests, row.CompletionTokens, 5*wantJobs)
				}
			}
		})
	}
}
