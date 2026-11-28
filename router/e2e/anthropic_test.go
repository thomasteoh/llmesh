package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func postAnthropic(t *testing.T, url, path, body string, header map[string]string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// Anthropic clients send the key in x-api-key, not Authorization.
func TestE2E_AnthropicXAPIKey(t *testing.T) {
	s := setupTestStack(t)
	body := `{"model":"absent","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`
	status, b := postAnthropic(t, s.URL, "/v1/messages", body, map[string]string{"x-api-key": s.APIKey})
	if status == http.StatusUnauthorized {
		t.Fatalf("x-api-key rejected: %s", b)
	}
	status, _ = postAnthropic(t, s.URL, "/v1/messages", body, map[string]string{"x-api-key": "sk-wrong"})
	if status != http.StatusUnauthorized {
		t.Errorf("wrong key: status %d, want 401", status)
	}
}

func TestE2E_AnthropicCountTokens(t *testing.T) {
	s := setupTestStack(t)
	body := `{"model":"any","messages":[{"role":"user","content":"one two three four five six"}],
		"tools":[{"name":"t","input_schema":{"type":"object","properties":{"path":{"type":"string","description":"a path to read"}}}}]}`
	status, b := postAnthropic(t, s.URL, "/v1/messages/count_tokens", body, map[string]string{"x-api-key": s.APIKey})
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, b)
	}
	var got struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	// Six words at 4/3 tokens each, plus the tool definition.
	if got.InputTokens <= 8 {
		t.Errorf("input_tokens = %d; want the messages and the tools counted", got.InputTokens)
	}

	if status, _ := postAnthropic(t, s.URL, "/v1/messages/count_tokens", body, nil); status != http.StatusUnauthorized {
		t.Errorf("no key: status %d, want 401", status)
	}
	if status, _ := postAnthropic(t, s.URL, "/v1/messages/count_tokens", `{"messages":[{"role":"user","content":[{"type":"document"}]}]}`,
		map[string]string{"x-api-key": s.APIKey}); status != http.StatusBadRequest {
		t.Errorf("unconvertible body: status %d, want 400", status)
	}
}
