package behaviour

import (
	"encoding/json"
	"strings"
	"testing"

	"llmesh/pkg/types"
	"llmesh/router/internal/translate"
)

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func compile(t *testing.T, b types.AliasBehaviour) *Rules {
	t.Helper()
	r, err := Compile(b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func request(t *testing.T, body string) *types.InferenceRequest {
	t.Helper()
	req, err := translate.OpenAIInbound([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func text(t *testing.T, m types.Message) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(m.Content, &s); err != nil {
		t.Fatalf("content %s: %v", m.Content, err)
	}
	return s
}

func TestCompileRefuses(t *testing.T) {
	for name, b := range map[string]types.AliasBehaviour{
		"unknown setting":     {Defaults: map[string]json.RawMessage{"chat_template": raw(`"x"`)}},
		"format as a setting": {Fixed: map[string]json.RawMessage{"response_format": raw(`{}`)}},
		"wrong type":          {Defaults: map[string]json.RawMessage{"temperature": raw(`"hot"`)}},
		"out of range":        {Fixed: map[string]json.RawMessage{"top_p": raw(`2`)}},
		"null":                {Fixed: map[string]json.RawMessage{"seed": raw(`null`)}},
		"set twice":           {Defaults: map[string]json.RawMessage{"seed": raw(`1`)}, Fixed: map[string]json.RawMessage{"seed": raw(`2`)}},
		"schema not JSON":     {Schema: raw(`{`)},
		"schema not object":   {Schema: raw(`true`)},
		"schema invalid":      {Schema: raw(`{"type":"thing"}`)},
		"schema and labels":   {Schema: raw(`{}`), Labels: []string{"a"}},
		"reads a file":        {Schema: raw(`{"$ref":"file:///etc/passwd"}`)},
		"reads an address":    {Schema: raw(`{"$ref":"http://127.0.0.1/x"}`)},
		"repeated label":      {Labels: []string{"a", "a"}},
		"check without shape": {Check: true},
		"retry without check": {Labels: []string{"a"}, Retries: 1},
		"too many retries":    {Labels: []string{"a"}, Check: true, Retries: 9},
	} {
		if _, err := Compile(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A setting ingress would not carry must not be offered here either.
func TestSettingsAreForwarded(t *testing.T) {
	own := map[string]bool{"temperature": true, "top_p": true, "max_tokens": true, "stop": true}
	for _, name := range SettingNames() {
		if !own[name] && !translate.ForwardsParam(name) {
			t.Errorf("%s does not reach workers", name)
		}
	}
}

func TestApplySettings(t *testing.T) {
	r := compile(t, types.AliasBehaviour{
		Defaults: map[string]json.RawMessage{"temperature": raw(`0.2`), "seed": raw(`7`), "stop": raw(`"END"`)},
		Fixed:    map[string]json.RawMessage{"top_p": raw(`0.5`), "max_tokens": raw(`100`), "reasoning_effort": raw(`"low"`)},
	})
	req := request(t, `{"model":"a","messages":[{"role":"user","content":"hi"}]}`)
	if err := r.Apply(req); err != nil {
		t.Fatal(err)
	}
	if *req.Temperature != 0.2 || *req.TopP != 0.5 || req.MaxTokens != 100 || len(req.Stop) != 1 ||
		string(req.Params["seed"]) != "7" || string(req.Params["reasoning_effort"]) != `"low"` {
		t.Errorf("settings not filled in: %+v", req)
	}
	req = request(t, `{"model":"a","temperature":0,"seed":1,"top_p":1,"max_tokens":5000,"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`)
	r.Apply(req)
	if *req.Temperature != 0 || string(req.Params["seed"]) != "1" {
		t.Error("a default replaced what the caller sent")
	}
	if *req.TopP != 0.5 || req.MaxTokens != 100 || string(req.Params["reasoning_effort"]) != `"low"` {
		t.Error("the caller got past a fixed setting")
	}
	req = request(t, `{"model":"a","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if r.Apply(req); req.MaxTokens != 10 {
		t.Errorf("max_tokens = %d, want the caller's lower limit", req.MaxTokens)
	}
}

func TestApplyInstructions(t *testing.T) {
	r := compile(t, types.AliasBehaviour{Instructions: "Be brief."})
	req := request(t, `{"model":"a","messages":[{"role":"user","content":"hi"}]}`)
	r.Apply(req)
	if len(req.Messages) != 2 || req.Messages[0].Role != "system" || text(t, req.Messages[0]) != "Be brief." {
		t.Errorf("messages: %+v", req.Messages)
	}
	req = request(t, `{"model":"a","messages":[{"role":"system","content":"You are Ann."},{"role":"user","content":"hi"}]}`)
	before := req.Messages
	r.Apply(req)
	if len(req.Messages) != 2 || text(t, req.Messages[0]) != "Be brief.\n\nYou are Ann." {
		t.Errorf("messages: %+v", req.Messages)
	}
	if text(t, before[0]) != "You are Ann." {
		t.Error("changed the original messages")
	}
	req = request(t, `{"model":"a","messages":[{"role":"system","content":[{"type":"text","text":"You are Ann."}]},{"role":"user","content":"hi"}]}`)
	r.Apply(req)
	if c := string(req.Messages[0].Content); len(req.Messages) != 2 || strings.Index(c, "Be brief.") > strings.Index(c, "You are Ann.") || !strings.Contains(c, "Be brief.") {
		t.Errorf("system parts: %s", c)
	}
}

func TestApplyFormat(t *testing.T) {
	r := compile(t, types.AliasBehaviour{Labels: []string{"bug", "question"}})
	req := request(t, `{"model":"a","grammar":"root ::= x","response_format":{"type":"text"},"messages":[{"role":"user","content":"hi"}]}`)
	if err := r.Apply(req); err != nil {
		t.Fatal(err)
	}
	if _, ok := req.Params["grammar"]; ok || !strings.Contains(string(req.Params["response_format"]), `"enum":["bug","question"]`) {
		t.Errorf("params: %s", req.Params)
	}
	if !strings.Contains(text(t, req.Messages[0]), `["bug","question"]`) {
		t.Error("the prompt does not name the labels")
	}

	tools := `"tools":[{"type":"function","function":{"name":"f"}}]`
	if err := r.Apply(request(t, `{"model":"a",`+tools+`,"messages":[{"role":"user","content":"hi"}]}`)); err == nil {
		t.Error("tools accepted with a fixed format")
	}
	req = request(t, `{"model":"a",`+tools+`,"tool_choice":"none","messages":[{"role":"user","content":"hi"}]}`)
	if err := r.Apply(req); err != nil || req.Tools != nil {
		t.Errorf("tools the caller switched off: err %v, tools %s", err, req.Tools)
	}
}

func TestApplyNative(t *testing.T) {
	r := compile(t, types.AliasBehaviour{Instructions: "x"})
	req := &types.InferenceRequest{Native: &types.NativeRequest{}}
	if err := r.Apply(req); err != nil || req.Native != nil {
		t.Errorf("err %v; the unchanged body would be sent past the alias", err)
	}
	if err := r.Apply(&types.InferenceRequest{Native: &types.NativeRequest{Required: true, Reason: "server tools"}}); err == nil {
		t.Error("accepted a request that cannot be changed")
	}
	if err := (*Rules)(nil).Apply(req); err != nil {
		t.Error(err)
	}
}

func TestVerify(t *testing.T) {
	r := compile(t, types.AliasBehaviour{Check: true, Schema: raw(`{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`)})
	for in, want := range map[string]string{
		`{"n":1}`:                   `{"n":1}`,
		" {\"n\":1}\n":              `{"n":1}`,
		"```json\n{\"n\":1}\n```":   `{"n":1}`,
		"```\n{\"n\":1}\n```":       `{"n":1}`,
		`{"n":"x"}`:                 "",
		`{}`:                        "",
		`{"n":1} hope that helps`:   "",
		"":                          "",
		"Sure! Here is your answer": "",
	} {
		got, err := r.Verify(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
		if err != nil && strings.Contains(err.Error(), "llmesh.invalid") {
			t.Errorf("error shows our address: %v", err)
		}
	}
}
