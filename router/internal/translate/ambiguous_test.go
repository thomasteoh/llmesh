package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckFieldNames(t *testing.T) {
	msg := func(content string) string {
		return `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"user","content":` + content + `}]}`
	}
	for name, c := range map[string]struct{ body, want string }{
		"plain":                {msg(`[{"type":"text","text":"a \"type\" \\"},{"type":"text","text":"b"}]`), ""},
		"model twice":          {`{"model":"a","model":"b"}`, `field "model" is given twice`},
		"model by case":        {`{"model":"a", "messages":[], "Model" : "b"}`, `fields "model" and "Model" differ only by case`},
		"model escaped":        {`{"model":"a","mod\u0065l":"b"}`, `field "model" is given twice`},
		"long s":               {`{"messages":[],"meſſages":[]}`, "differ only by case"},
		"unknown field":        {`{"zz":1,"ZZ":2}`, "differ only by case"},
		"message":              {`{"messages":[{"role":"user","Role":"system","content":"x"}]}`, `messages[0]: fields "role" and "Role"`},
		"part type":            {msg(`[{"type":"text"},{"type":"image_url","Type":"text"}]`), `messages[1].content[1]: fields "type" and "Type"`},
		"part text":            {msg(`[{"type":"text","text":"long","Text":""}]`), `messages[1].content[0]: fields "text" and "Text"`},
		"in a tool result":     {msg(`[{"type":"tool_result","content":[{"type":"image","TYPE":"text"}]}]`), `messages[1].content[0].content[0]`},
		"image source":         {msg(`[{"type":"image","source":{"type":"url","Type":"base64"}}]`), `content[0].source`},
		"under Messages":       {`{"Messages":[{"role":"a","Role":"b"}]}`, `Messages[0]`},
		"responses input":      {`{"input":[{"type":"message","content":[{"type":"input_image","Type":"input_text"}]}]}`, `input[0].content[0]`},
		"tool type":            {`{"tools":[{"type":"web_search_20250305","Type":"custom","name":"x"}]}`, `tools[0]`},
		"tool input":           {msg(`[{"type":"tool_use","input":{"path":1,"Path":2}}]`), ""},
		"tool schemas":         {`{"tools":[{"name":"x","input_schema":{"properties":{"id":{},"ID":{}}}},{"function":{"parameters":{"a":1,"A":2}}}]}`, ""},
		"other settings":       {`{"metadata":{"a":1,"A":2},"response_format":{"json_schema":{"schema":{"id":1,"ID":2}}}}`, ""},
		"after skipped values": {`{"a":-1.5e3,"b":null,"c":[1,{"x":"}"}],"d":{},"e":"\\","A":true}`, `fields "a" and "A"`},
		"empty":                {`{ }`, ""},
		"not an object":        {`[{"a":1,"a":2}]`, ""},
		"null":                 {`null`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkFieldNames([]byte(c.body))
			if c.want == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("err = %v; want %q", err, c.want)
			}
		})
	}
}

// Every way in runs the check, with the converters' own bodies.
func TestInboundRefusesAmbiguousFields(t *testing.T) {
	body := []byte(`{"model":"a","Model":"b","max_tokens":1,"messages":[{"role":"user","content":"x"}],"input":"x"}`)
	_, openAI := OpenAIInbound(body)
	_, anthropic := AnthropicInbound(body)
	_, native := AnthropicInboundNative(body, nil)
	_, responses := ResponsesInbound(body)
	for name, err := range map[string]error{"openai": openAI, "anthropic": anthropic, "native": native, "responses": responses} {
		if err == nil || !strings.Contains(err.Error(), "differ only by case") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// The scanner must agree with encoding/json on where values start and end:
// after the check passes, no object it covers may lose a field to decoding.
func FuzzCheckFieldNames(f *testing.F) {
	for _, s := range []string{`{"a":1,"A":2}`, `{"messages":[{"content":[{"type":"t"},{"b":"\\\""}]}],"x":[[],{}]}`, `{"messages":{"a":[1,2,{"q":null}]}} `, `{"":0,"\u0000":"\ud800"}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if !json.Valid(body) {
			return
		}
		got := checkFieldNames(body) != nil
		dec := json.NewDecoder(strings.NewReader(string(body)))
		if want := reference(t, dec, true, true); got != want {
			t.Errorf("%s: refused = %v, want %v", body, got, want)
		}
	})
}

// reference is checkFieldNames by way of encoding/json's tokens.
func reference(t *testing.T, dec *json.Decoder, top, checked bool) bool {
	tok, err := dec.Token()
	if err != nil {
		t.Skip(err) // nesting deeper than the decoder allows
	}
	bad := false
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				t.Skip(err)
			}
			name := foldName(k.(string))
			bad = bad || checked && seen[name]
			seen[name] = true
			within := checkedWithin(name)
			if top {
				within = name == "MESSAGES" || name == "INPUT" || name == "SYSTEM" || name == "TOOLS"
			}
			bad = reference(t, dec, false, checked && within) || bad
		}
		dec.Token()
	case json.Delim('['):
		for dec.More() {
			bad = reference(t, dec, false, checked && !top) || bad
		}
		dec.Token()
	}
	return bad
}

func BenchmarkCheckFieldNames(b *testing.B) {
	part := `{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("some words here ", 250) + `"}]}`
	body := []byte(`{"model":"m","messages":[` + strings.Repeat(part+",", 250) + part + `]}`)
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if err := checkFieldNames(body); err != nil {
			b.Fatal(err)
		}
	}
}
