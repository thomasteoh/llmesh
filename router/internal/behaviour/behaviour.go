// Package behaviour applies what an alias asks for beyond a choice of model:
// instructions, settings, and a format its answers must follow.
package behaviour

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"llmesh/pkg/types"
)

const (
	maxInstructions = 64 << 10
	maxSchema       = 64 << 10
	maxLabels       = 200
	// MaxRetries bounds how often one request may be run again.
	MaxRetries = 3
)

// Rules is an alias's behaviour, checked and ready to apply. nil does nothing.
type Rules struct {
	types.AliasBehaviour
	schema  *jsonschema.Schema
	system  string // Instructions, and the format in words
	respFmt json.RawMessage
}

// noLoader refuses schemas that refer to files or other addresses.
type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, errors.New("references outside the schema are not allowed")
}

// IsZero reports whether b changes nothing.
func IsZero(b types.AliasBehaviour) bool {
	return b.Instructions == "" && len(b.Defaults) == 0 && len(b.Fixed) == 0 && len(b.Schema) == 0 && len(b.Labels) == 0
}

// Compile checks b, with errors fit for whoever wrote it.
func Compile(b types.AliasBehaviour) (*Rules, error) {
	r := &Rules{AliasBehaviour: b, system: strings.TrimSpace(b.Instructions)}
	if len(b.Instructions) > maxInstructions {
		return nil, fmt.Errorf("instructions are longer than %d KB", maxInstructions>>10)
	}
	for _, set := range []map[string]json.RawMessage{b.Defaults, b.Fixed} {
		for name, v := range set {
			if err := checkSetting(name, v); err != nil {
				return nil, err
			}
		}
	}
	for name := range b.Fixed {
		if _, both := b.Defaults[name]; both {
			return nil, fmt.Errorf("%s is set both as a default and as fixed", name)
		}
	}
	if b.Retries < 0 || b.Retries > MaxRetries {
		return nil, fmt.Errorf("retries must be between 0 and %d", MaxRetries)
	}

	schema, how := b.Schema, ""
	switch {
	case len(b.Schema) > 0 && len(b.Labels) > 0:
		return nil, errors.New("set either a schema or a list of labels, not both")
	case len(b.Labels) > 0:
		if len(b.Labels) > maxLabels {
			return nil, fmt.Errorf("more than %d labels", maxLabels)
		}
		seen := map[string]bool{}
		for _, l := range b.Labels {
			if l == "" || seen[l] {
				return nil, fmt.Errorf("label %q is blank or repeated", l)
			}
			seen[l] = true
		}
		schema = mustJSON(map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"label": map[string]any{"type": "string", "enum": b.Labels}},
			"required":             []string{"label"},
			"additionalProperties": false,
		})
		how = `Reply with only a JSON object of the form {"label": "..."}, where the label is one of: ` + string(mustJSON(b.Labels))
	case len(b.Schema) > 0:
		if len(b.Schema) > maxSchema {
			return nil, fmt.Errorf("the schema is longer than %d KB", maxSchema>>10)
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(b.Schema, &obj) != nil || obj == nil {
			return nil, errors.New("the schema must be a JSON object")
		}
		var compact bytes.Buffer
		json.Compact(&compact, b.Schema)
		schema = compact.Bytes()
		how = "Reply with only JSON that follows this JSON Schema: " + compact.String()
	default:
		if b.Check || b.Retries > 0 {
			return nil, errors.New("checking answers needs a schema or labels to check them against")
		}
		return r, nil
	}
	if b.Retries > 0 && !b.Check {
		return nil, errors.New("retries need answers to be checked")
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return nil, fmt.Errorf("the schema is not valid JSON: %w", err)
	}
	const url = "https://llmesh.invalid/alias"
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	if err := c.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("the schema is not valid: %w", err)
	}
	if r.schema, err = c.Compile(url); err != nil {
		return nil, fmt.Errorf("the schema is not valid: %s", brief(err))
	}
	// The backend may enforce the format, or ignore it. Saying it in words
	// works for both, and models do better when they know what is expected.
	if r.system != "" {
		r.system += "\n\n"
	}
	r.system += how
	r.respFmt = mustJSON(map[string]any{
		"type":        "json_schema",
		"json_schema": map[string]any{"name": "answer", "strict": true, "schema": json.RawMessage(schema)},
	})
	return r, nil
}

// settings are those an alias may set, with what their values must be. The
// answer's format is left out: Schema and Labels decide that.
var settings = map[string]func(json.RawMessage) error{
	"temperature":          number(0, 5),
	"top_p":                number(0, 1),
	"max_tokens":           whole(1),
	"stop":                 stopWords,
	"seed":                 whole(math.MinInt64),
	"frequency_penalty":    number(-2, 2),
	"presence_penalty":     number(-2, 2),
	"top_k":                whole(0),
	"min_p":                number(0, 1),
	"typical_p":            number(0, 1),
	"repeat_penalty":       number(0, 10),
	"reasoning_effort":     decodes[string]("text"),
	"parallel_tool_calls":  decodes[bool]("true or false"),
	"logit_bias":           decodes[map[string]float64]("an object of numbers"),
	"chat_template_kwargs": decodes[map[string]any]("an object"),
}

// SettingNames lists the settings an alias may set.
func SettingNames() []string {
	out := make([]string, 0, len(settings))
	for name := range settings {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func checkSetting(name string, v json.RawMessage) error {
	check, ok := settings[name]
	if !ok {
		return fmt.Errorf("an alias cannot set %q; it can set %s", name, strings.Join(SettingNames(), ", "))
	}
	if string(bytes.TrimSpace(v)) == "null" {
		return fmt.Errorf("%s has no value", name)
	}
	if err := check(v); err != nil {
		return fmt.Errorf("%s must be %w", name, err)
	}
	return nil
}

func decodes[T any](what string) func(json.RawMessage) error {
	return func(v json.RawMessage) error {
		var t T
		if json.Unmarshal(v, &t) != nil {
			return errors.New(what)
		}
		return nil
	}
}

func number(lo, hi float64) func(json.RawMessage) error {
	return func(v json.RawMessage) error {
		var n float64
		if json.Unmarshal(v, &n) != nil || n < lo || n > hi {
			return fmt.Errorf("a number from %v to %v", lo, hi)
		}
		return nil
	}
}

func whole(lo int64) func(json.RawMessage) error {
	return func(v json.RawMessage) error {
		var n int64
		if json.Unmarshal(v, &n) != nil || n < lo {
			if lo == math.MinInt64 {
				return errors.New("a whole number")
			}
			return fmt.Errorf("a whole number of at least %d", lo)
		}
		return nil
	}
}

func stopWords(v json.RawMessage) error {
	if len(stopList(v)) == 0 {
		return errors.New("text or a list of texts")
	}
	return nil
}

func stopList(v json.RawMessage) []string {
	var one string
	if json.Unmarshal(v, &one) == nil {
		return []string{one}
	}
	var many []string
	json.Unmarshal(v, &many)
	return many
}

// Apply changes req to what the alias asks for. An error is the caller's: the
// request wants something the alias rules out.
func (r *Rules) Apply(req *types.InferenceRequest) error {
	if r == nil {
		return nil
	}
	if req.Native != nil && req.Native.Required {
		// Its body goes to the backend as it is, past everything here.
		return fmt.Errorf("model %q changes requests, which this one does not allow: %s", req.Model, req.Native.Reason)
	}
	if r.respFmt != nil && len(req.Tools) > 0 {
		var choice string
		if json.Unmarshal(req.ToolChoice, &choice); choice != "none" {
			return fmt.Errorf("model %q answers in a fixed format, so it cannot be used with tools", req.Model)
		}
		req.Tools, req.ToolChoice = nil, nil
	}
	req.Native = nil
	// Params may be shared with whoever built the request.
	params := make(map[string]json.RawMessage, len(req.Params)+len(r.Defaults)+len(r.Fixed)+1)
	for k, v := range req.Params {
		params[k] = v
	}
	req.Params = params
	for name, v := range r.Defaults {
		set(req, name, v, false)
	}
	for name, v := range r.Fixed {
		set(req, name, v, true)
	}
	if r.respFmt != nil {
		delete(params, "json_schema")
		delete(params, "grammar")
		params["response_format"] = r.respFmt
	}
	if r.system != "" {
		req.Messages = withInstructions(req.Messages, r.system)
	}
	return nil
}

func set(req *types.InferenceRequest, name string, v json.RawMessage, fixed bool) {
	switch name {
	case "temperature":
		if fixed || req.Temperature == nil {
			req.Temperature = float(v)
		}
	case "top_p":
		if fixed || req.TopP == nil {
			req.TopP = float(v)
		}
	case "max_tokens":
		var n int
		json.Unmarshal(v, &n)
		// Fixed, it is a ceiling: asking for less is no way around it.
		if req.MaxTokens <= 0 || fixed && req.MaxTokens > n {
			req.MaxTokens = n
		}
	case "stop":
		if fixed || len(req.Stop) == 0 {
			req.Stop = stopList(v)
		}
	default:
		if _, sent := req.Params[name]; fixed || !sent {
			req.Params[name] = v
		}
	}
}

func float(v json.RawMessage) *float64 {
	var f float64
	json.Unmarshal(v, &f)
	return &f
}

// withInstructions puts text at the very start, before the caller's system
// prompt and in the same message: many chat templates take only one. Being
// first and always the same, it is a prefix every user of the alias shares.
func withInstructions(msgs []types.Message, text string) []types.Message {
	first := types.Message{Role: "system", Content: mustJSON(text)}
	rest := msgs
	if len(msgs) > 0 && (msgs[0].Role == "system" || msgs[0].Role == "developer") {
		var s string
		var parts []json.RawMessage
		switch {
		case json.Unmarshal(msgs[0].Content, &s) == nil:
			first, rest = msgs[0], msgs[1:]
			if s != "" {
				text += "\n\n" + s
			}
			first.Content = mustJSON(text)
		case json.Unmarshal(msgs[0].Content, &parts) == nil:
			first, rest = msgs[0], msgs[1:]
			part := mustJSON(map[string]string{"type": "text", "text": text + "\n\n"})
			first.Content = mustJSON(append([]json.RawMessage{part}, parts...))
		}
	}
	return append([]types.Message{first}, rest...)
}

// Checks reports whether answers are held back to be checked.
func (r *Rules) Checks() bool { return r != nil && r.Check && r.schema != nil }

// Verify returns the JSON in an answer if it follows the schema. The error says
// what is wrong with it, for the model and the caller alike.
func (r *Rules) Verify(answer string) (ok string, err error) {
	answer = unfence(strings.TrimSpace(answer))
	if answer == "" {
		return "", errors.New("the answer is empty")
	}
	if err := checkable(answer); err != nil {
		return "", err
	}
	// The answer is the model's, and so in part the caller's. Whatever it does
	// to the validator must cost no more than this answer.
	defer func() {
		if p := recover(); p != nil {
			ok, err = "", errors.New("the answer could not be checked")
		}
	}()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(answer))
	if err != nil {
		return "", errors.New("the answer is not valid JSON")
	}
	if err := r.schema.Validate(v); err != nil {
		return "", errors.New(brief(err))
	}
	return answer, nil
}

// unfence takes JSON out of the Markdown code block that models like to put
// around it when nothing stops them.
func unfence(s string) string {
	body, ok := strings.CutPrefix(s, "```")
	if !ok {
		return s
	}
	if body, ok = strings.CutSuffix(body, "```"); !ok {
		return s
	}
	if _, rest, ok := strings.Cut(body, "\n"); ok {
		return strings.TrimSpace(rest)
	}
	return s
}

// brief drops the heading of a schema error, which names our made-up address,
// and keeps the rest to a sensible length.
func brief(err error) string {
	msg := err.Error()
	if _, rest, ok := strings.Cut(msg, "\n"); ok {
		msg = rest
	}
	lines := strings.Split(msg, "\n")
	for i := range lines {
		lines[i] = strings.TrimPrefix(strings.TrimSpace(lines[i]), "- ")
	}
	msg = strings.Join(lines, "; ")
	if r := []rune(msg); len(r) > 500 {
		msg = string(r[:500]) + "…"
	}
	return msg
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

const (
	maxAnswerDepth = 1000
	maxNumberLen   = 400
	maxExponent    = 400 // floats end at 308
)

// checkable refuses valid JSON that cannot be judged safely: numbers so large
// that the exact arithmetic of validation would take minutes, and objects that
// name a field twice, of which the check would see one and the caller perhaps
// the other. Invalid JSON is left for the parser to describe.
func checkable(answer string) error {
	dec := json.NewDecoder(strings.NewReader(answer))
	dec.UseNumber()
	type level struct {
		names map[string]bool // nil in an array
		value bool            // the next token in an object is a value
	}
	var open []level
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		top := len(open) - 1
		if d, is := tok.(json.Delim); is && (d == '}' || d == ']') {
			open = open[:top]
			continue
		}
		if top >= 0 && open[top].names != nil {
			if !open[top].value {
				name := tok.(string)
				if open[top].names[name] {
					return fmt.Errorf("the answer has field %q twice", clip(name))
				}
				open[top].names[name], open[top].value = true, true
				continue
			}
			open[top].value = false
		}
		switch v := tok.(type) {
		case json.Delim:
			if len(open) >= maxAnswerDepth {
				return errors.New("the answer is nested too deeply")
			}
			l := level{}
			if v == '{' {
				l.names = map[string]bool{}
			}
			open = append(open, l)
		case json.Number:
			s := v.String()
			if i := strings.IndexAny(s, "eE"); i >= 0 {
				if e, err := strconv.Atoi(s[i+1:]); err != nil || e > maxExponent || e < -maxExponent {
					return errors.New("the answer has a number out of range")
				}
			}
			if len(s) > maxNumberLen {
				return errors.New("the answer has a number that is too long")
			}
		}
	}
}

func clip(s string) string {
	if len(s) > 60 {
		return strings.ToValidUTF8(s[:60], "") + "…"
	}
	return s
}
