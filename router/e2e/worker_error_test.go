package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"llmesh/pkg/types"
)

// What a worker's backend answered decides what the caller is told, in the
// shape and with the error types of the API it called.
func TestE2E_WorkerErrorStatusReachesCaller(t *testing.T) {
	routerURL, apiKey, clientToken, cleanup := setupTestRouter(t)
	defer cleanup()
	conn := connectMockClient(t, routerURL, clientToken, []types.ModelInfo{{Name: "test-llama"}})
	waitForModel(t, routerURL, apiKey, "test-llama")

	// The prompt names the case; the worker fails the job accordingly, after
	// some output when the case says so.
	cases := map[string]struct {
		msg                          types.ErrorMsg
		status                       int
		openAI, anthropic, responses string
		retryAfter                   string
		hidden                       bool // the worker's reason is kept from the caller
	}{
		"rejected": {types.ErrorMsg{Status: 400, Final: true}, 400,
			"invalid_request_error", "invalid_request_error", "invalid_prompt", "", false},
		"too-large": {types.ErrorMsg{Status: 413, Final: true}, 413,
			"invalid_request_error", "request_too_large", "invalid_prompt", "", false},
		"limited": {types.ErrorMsg{Status: 429, Final: true, RetryAfter: 7}, 429,
			"rate_limit_error", "rate_limit_error", "rate_limit_exceeded", "7", true},
		"overloaded": {types.ErrorMsg{Status: 529, Final: true}, 529,
			"service_unavailable", "overloaded_error", "server_error", "", true},
		"credentials": {types.ErrorMsg{Status: 401}, 502,
			"worker_error", "api_error", "server_error", "", true},
		"old worker": {types.ErrorMsg{Final: true}, 502,
			"worker_error", "api_error", "server_error", "", false},
	}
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
			prompt := string(job.Request.Messages[len(job.Request.Messages)-1].Content)
			for name, c := range cases {
				if !strings.Contains(prompt, name) {
					continue
				}
				if strings.Contains(prompt, "midway") {
					b, _ := json.Marshal(types.ChunkMsg{Type: "chunk", RequestID: job.Request.ID, Delta: "partial"})
					conn.WriteMessage(websocket.TextMessage, b)
				}
				m := c.msg
				m.Type, m.RequestID, m.Message = "error", job.Request.ID, "the backend said why"
				b, _ := json.Marshal(m)
				conn.WriteMessage(websocket.TextMessage, b)
			}
		}
	}()

	post := func(path string, body map[string]any) (*http.Response, string) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", routerURL+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp, string(out)
	}
	for name, c := range cases {
		for _, api := range []struct{ path, kind, midway string }{
			{"/v1/chat/completions", c.openAI, `"type":"` + c.openAI + `"`},
			{"/v1/messages", c.anthropic, `"type":"` + c.anthropic + `"`},
			{"/v1/responses", c.openAI, `"code":"` + c.responses + `"`},
		} {
			for _, mode := range []string{"batch", "stream", "midway"} {
				label := fmt.Sprintf("%s %s %s", name, api.path, mode)
				prompt := name + " " + mode
				body := map[string]any{"model": "test-llama", "stream": mode != "batch", "max_tokens": 10}
				if api.path == "/v1/responses" {
					delete(body, "max_tokens")
					body["input"] = prompt
				} else {
					body["messages"] = []map[string]string{{"role": "user", "content": prompt}}
				}
				resp, out := post(api.path, body)
				if strings.Contains(out, "the backend said why") == c.hidden {
					t.Errorf("%s: reason hidden should be %v: %s", label, c.hidden, out)
				}
				if mode == "midway" {
					// The 200 has gone; the error is an event in the stream.
					if resp.StatusCode != 200 || !strings.Contains(out, api.midway) || !strings.Contains(out, "partial") {
						t.Errorf("%s: %d, want an error event with %s: %s", label, resp.StatusCode, api.midway, out)
					}
					continue
				}
				var got struct {
					Type  string `json:"type"`
					Error struct {
						Type string `json:"type"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Errorf("%s: body is not JSON: %s", label, out)
				}
				if resp.StatusCode != c.status || got.Error.Type != api.kind || resp.Header.Get("Retry-After") != c.retryAfter {
					t.Errorf("%s: got %d %q retry-after %q, want %d %q %q", label, resp.StatusCode, got.Error.Type,
						resp.Header.Get("Retry-After"), c.status, api.kind, c.retryAfter)
				}
				if (api.path == "/v1/messages") != (got.Type == "error") {
					t.Errorf("%s: wrong API's error shape: %s", label, out)
				}
			}
		}
	}
}
