package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
)

// replies serves a model with the given answers in turn, the last one for good,
// and keeps the requests it got.
type replies struct {
	mu       sync.Mutex
	answers  []string
	finish   string
	requests []types.InferenceRequest
}

func (p *replies) got() []types.InferenceRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]types.InferenceRequest(nil), p.requests...)
}

func (p *replies) connect(t *testing.T, s *testStack, token, model string) {
	t.Helper()
	conn := connectMockClient(t, s.URL, token, []types.ModelInfo{{Name: model}})
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var job types.JobMsg
			if json.Unmarshal(data, &job) != nil || job.Type != "job" {
				continue
			}
			p.mu.Lock()
			p.requests = append(p.requests, job.Request)
			answer := p.answers[min(len(p.requests), len(p.answers))-1]
			finish := p.finish
			p.mu.Unlock()
			if finish == "" {
				finish = "stop"
			}
			half := len(answer) / 2
			for _, c := range []types.ChunkMsg{
				{Delta: answer[:half]}, {Delta: answer[half:]},
				{Done: true, FinishReason: finish, Usage: &types.UsageInfo{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}},
			} {
				c.Type, c.RequestID = "chunk", job.Request.ID
				b, _ := json.Marshal(c)
				conn.WriteMessage(websocket.TextMessage, b)
			}
		}
	}()
	waitForModel(t, s.URL, s.APIKey, model)
}

func setAlias(t *testing.T, s *testStack, alias string, b types.AliasBehaviour, models ...string) {
	t.Helper()
	for i, m := range models {
		if err := s.State.AddAliasWithPriority(alias, m, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.State.SetAliasBehaviour(alias, b); err != nil {
		t.Fatal(err)
	}
}

func post(t *testing.T, s *testStack, key, path, body string) (int, string) {
	t.Helper()
	resp, err := apiPost(s.URL+path, key, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return resp.StatusCode, sb.String()
		}
	}
}

func TestE2E_AliasShapesRequests(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	w := &replies{answers: []string{"ok"}}
	w.connect(t, s, s.ClientToken, "m")
	setAlias(t, s, "helper", types.AliasBehaviour{
		Instructions: "Be brief.",
		Defaults:     map[string]json.RawMessage{"seed": json.RawMessage(`7`)},
		Fixed:        map[string]json.RawMessage{"temperature": json.RawMessage(`0`)},
	}, "m")

	paths := map[string]string{
		"/v1/chat/completions": `{"model":"%","temperature":1,"messages":[{"role":"system","content":"You are Ann."},{"role":"user","content":"hi"}]}`,
		"/v1/messages":         `{"model":"%","temperature":1,"max_tokens":50,"system":"You are Ann.","messages":[{"role":"user","content":"hi"}]}`,
		"/v1/responses":        `{"model":"%","temperature":1,"instructions":"You are Ann.","input":"hi"}`,
	}
	for path, body := range paths {
		for _, model := range []string{"helper", "helper@testuser/test-client"} {
			before := len(w.got())
			if code, out := post(t, s, s.APIKey, path, strings.Replace(body, "%", model, 1)); code != 200 || !strings.Contains(out, "ok") {
				t.Fatalf("%s: %d %s", path, code, out)
			}
			got := w.got()[before]
			if string(got.Messages[0].Content) != `"Be brief.\n\nYou are Ann."` || len(got.Messages) != 2 {
				t.Errorf("%s %s: messages %s", path, model, got.Messages[0].Content)
			}
			if got.Temperature == nil || *got.Temperature != 0 || string(got.Params["seed"]) != "7" {
				t.Errorf("%s %s: settings not applied: %+v", path, model, got)
			}
		}
	}
	// The model itself is untouched.
	post(t, s, s.APIKey, "/v1/chat/completions", strings.Replace(paths["/v1/chat/completions"], "%", "m", 1))
	if got := w.got(); *got[len(got)-1].Temperature != 1 {
		t.Error("the alias changed a request to its model")
	}

	count := func(model string) string {
		_, out := post(t, s, s.APIKey, "/v1/messages/count_tokens", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
		return out
	}
	if count("helper") == count("m") {
		t.Error("token counts leave out the instructions")
	}
}

func TestE2E_AliasChecksAnswers(t *testing.T) {
	const ask = `{"model":"triage","messages":[{"role":"user","content":"charged twice"}]`
	labels := types.AliasBehaviour{Labels: []string{"billing", "other"}, Check: true, Retries: 1}

	for name, path := range map[string]string{"openai": "/v1/chat/completions", "anthropic": "/v1/messages", "responses": "/v1/responses"} {
		for _, stream := range []string{"false", "true"} {
			t.Run(name+" stream "+stream, func(t *testing.T) {
				s := setupTestStack(t)
				defer s.Cleanup()
				w := &replies{answers: []string{"It is billing.", "```json\n{\"label\":\"billing\"}\n```"}}
				w.connect(t, s, s.ClientToken, "m")
				setAlias(t, s, "triage", labels, "m")
				body := ask + `,"max_tokens":50,"stream":` + stream + `}`
				if name == "responses" {
					body = `{"model":"triage","input":"charged twice","stream":` + stream + `}`
				}
				code, out := post(t, s, s.APIKey, path, body)
				if code != 200 || !strings.Contains(out, `billing\"}`) || strings.Contains(out, "It is") || strings.Contains(out, "```") {
					t.Fatalf("%d %s", code, out)
				}
				got := w.got()
				if len(got) != 2 || got[0].ID == got[1].ID {
					t.Fatalf("%d attempts, want 2 with their own IDs", len(got))
				}
				if !strings.Contains(string(got[0].Params["response_format"]), `"billing"`) {
					t.Error("the backend was not asked to enforce the format")
				}
				if n := len(got[1].Messages); n != len(got[0].Messages)+2 || string(got[1].Messages[n-2].Content) != `"It is billing."` {
					t.Errorf("the retry does not show what was wrong: %+v", got[1].Messages)
				}
				if rows := s.Stats.ByModel(); len(rows) != 1 || rows[0].PromptTokens != 20 {
					t.Errorf("usage %+v, want both attempts counted for m", rows)
				}
			})
		}
	}

	t.Run("gives up", func(t *testing.T) {
		s := setupTestStack(t)
		defer s.Cleanup()
		w := &replies{answers: []string{`{"label":"refunds"}`}}
		w.connect(t, s, s.ClientToken, "m")
		setAlias(t, s, "triage", labels, "m")
		for _, stream := range []string{"false", "true"} {
			code, out := post(t, s, s.APIKey, "/v1/chat/completions", ask+`,"stream":`+stream+`}`)
			if code != http.StatusBadGateway || !strings.Contains(out, "does not follow the format") {
				t.Errorf("stream %s: %d %s", stream, code, out)
			}
		}
		if n := len(w.got()); n != 4 {
			t.Errorf("%d attempts, want 2 for each request", n)
		}
	})

	t.Run("cut off", func(t *testing.T) {
		s := setupTestStack(t)
		defer s.Cleanup()
		w := &replies{answers: []string{`{"label":"bil`}, finish: "length"}
		w.connect(t, s, s.ClientToken, "m")
		setAlias(t, s, "triage", labels, "m")
		if code, out := post(t, s, s.APIKey, "/v1/chat/completions", ask+`}`); code != http.StatusBadGateway || !strings.Contains(out, "length limit") || len(w.got()) != 1 {
			t.Errorf("%d %s after %d attempts", code, out, len(w.got()))
		}
	})

	t.Run("another model", func(t *testing.T) {
		s := setupTestStack(t)
		defer s.Cleanup()
		bad, good := &replies{answers: []string{"no"}}, &replies{answers: []string{`{"label":"other"}`}}
		bad.connect(t, s, s.ClientToken, "small")
		if err := s.State.AddClientToken(admin.ClientToken{Name: "two", Owner: "testuser", TokenHash: admin.HashSecret("token-two"), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		good.connect(t, s, "token-two", "big")
		setAlias(t, s, "triage", labels, "small", "big")
		if code, out := post(t, s, s.APIKey, "/v1/chat/completions", ask+`}`); code != 200 || len(bad.got()) != 1 || len(good.got()) != 1 {
			t.Errorf("%d %s; small ran %d times, big %d", code, out, len(bad.got()), len(good.got()))
		}
	})

	t.Run("tools", func(t *testing.T) {
		s := setupTestStack(t)
		defer s.Cleanup()
		(&replies{answers: []string{"x"}}).connect(t, s, s.ClientToken, "m")
		setAlias(t, s, "triage", labels, "m")
		if code, out := post(t, s, s.APIKey, "/v1/chat/completions", ask+`,"tools":[{"type":"function","function":{"name":"f"}}]}`); code != 400 || !strings.Contains(out, "tools") {
			t.Errorf("%d %s", code, out)
		}
	})
}

// Only good answers are kept, and a repeat of one is not run again.
func TestE2E_AliasCheckedAnswersAreCached(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	if err := s.State.SetRequestOpt("reqopt.response_cache", true); err != nil {
		t.Fatal(err)
	}
	w := &replies{answers: []string{"no", `{"label":"other"}`}}
	w.connect(t, s, s.ClientToken, "m")
	setAlias(t, s, "triage", types.AliasBehaviour{Labels: []string{"other"}, Check: true, Retries: 1}, "m")
	for range 2 {
		code, out := post(t, s, s.APIKey, "/v1/chat/completions", `{"model":"triage","temperature":0,"messages":[{"role":"user","content":"hi"}]}`)
		if code != 200 || !strings.Contains(out, `other`) {
			t.Fatalf("%d %s", code, out)
		}
	}
	if n := len(w.got()); n != 2 {
		t.Errorf("%d runs, want 2", n)
	}
}

func TestE2E_KeyForOneAlias(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	(&replies{answers: []string{"ok"}}).connect(t, s, s.ClientToken, "m")
	setAlias(t, s, "helper", types.AliasBehaviour{Instructions: "Be brief."}, "m")
	if err := s.State.AddAlias("other", "m"); err != nil {
		t.Fatal(err)
	}
	if err := s.State.AddAPIKey(admin.APIKey{Label: "one", Owner: "testuser", KeyHash: admin.HashSecret("sk-one"),
		Scope: admin.KeyScope{Models: []string{"helper"}}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]int{"helper": 200, "helper@test-client": 200, "m": 403, "other": 403, "any": 403, "m@test-client": 403} {
		if code, out := post(t, s, "sk-one", "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`); code != want {
			t.Errorf("%s: %d %s, want %d", model, code, out, want)
		}
	}
	for _, path := range []string{"/v1/models", "/v1/models/slots"} {
		if out := get(t, s, "sk-one", path); !strings.Contains(out, `"helper"`) || strings.Contains(out, `"m"`) || strings.Contains(out, `"other"`) {
			t.Errorf("%s: %s", path, out)
		}
	}
}

// A silent worker's request is queued again under the model, not under the
// name the caller used, which the scheduler cannot resolve.
func TestE2E_SilentPinnedBatchIsRetried(t *testing.T) {
	s := setupTestStack(t)
	defer s.Cleanup()
	s.API.ActivityTimeout = 200 * time.Millisecond
	n := 0
	slowWorker(t, s, "m", func(id string, send func(types.ChunkMsg)) {
		if n++; n == 1 {
			send(types.ChunkMsg{RequestID: id})
			return
		}
		answer(0)(id, send)
	})
	s.API.TTFTTimeout = 5 * time.Second
	if code, out := postBatch(t, s, "m@test-client"); code != 200 {
		t.Errorf("%d %s", code, out)
	}
}
