package behaviour

import (
	"encoding/json"
	"regexp"
	"testing"

	"llmesh/pkg/types"
)

func rvRules(t *testing.T, schema string) *Rules {
	r, err := Compile(types.AliasBehaviour{Schema: json.RawMessage(schema), Check: true})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestHugeExponent(t *testing.T) {
	for _, s := range []string{`{"type":"number","minimum":0}`, `{"type":"number","multipleOf":2}`, `{"type":"integer"}`, `{"enum":[1,2]}`, `{"type":"array","uniqueItems":true}`, `{"const":1}`} {
		for _, a := range []string{"1e1000001", "1e9999999999999", "[1e1000001,1e1000001]"} {
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("schema %s answer %s: PANIC %v", s, a, p)
					}
				}()
				_, err := rvRules(t, s).Verify(a)
				t.Logf("%s %s: %v", s, a, err)
			}()
		}
	}
}

func TestDuplicateKeys(t *testing.T) {
	r, _ := Compile(types.AliasBehaviour{Labels: []string{"a", "b"}, Check: true})
	if out, err := r.Verify(`{"label":"DROP","label":"a"}`); err == nil {
		t.Errorf("accepted %s", out)
	}
}

func FuzzVerify(f *testing.F) {
	f.Add(`{"a":1.5,"b":["x"]}`)
	f.Add("```json\n{\"a\":1}\n```")
	r, err := Compile(types.AliasBehaviour{Check: true, Schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"number","maximum":5},"b":{"type":"array","items":{"type":"string","maxLength":3}}},"required":["a"],"additionalProperties":false}`)})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if rvBigExp.MatchString(s) {
			return // TestHugeExponent has those
		}
		out, err := r.Verify(s)
		if err != nil {
			return
		}
		var v struct {
			A *float64
			B []string
		}
		if json.Unmarshal([]byte(out), &v) != nil || v.A == nil || *v.A > 5 {
			t.Fatalf("accepted %q", out)
		}
	})
}

var rvBigExp = regexp.MustCompile(`[eE][+-]?[0-9]{4,}`)
