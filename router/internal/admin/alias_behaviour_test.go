package admin

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"llmesh/pkg/types"
)

func TestAliasBehaviour_StoredAndRemovedWithTheAlias(t *testing.T) {
	s := aliasTestState(t)
	b := types.AliasBehaviour{Instructions: "Be brief."}
	if err := s.SetAliasBehaviour("chat", b); err == nil {
		t.Error("stored for an alias that does not exist")
	}
	must(t, s.AddAlias("chat", "m1"))
	must(t, s.AddAlias("chat", "m2"))
	if r, err := s.AliasRules("chat"); r != nil || err != nil {
		t.Fatalf("a plain alias has rules: %v, %v", r, err)
	}
	must(t, s.SetAliasBehaviour("chat", b))
	if r, err := s.AliasRules("chat"); err != nil || r == nil || r.Instructions != "Be brief." {
		t.Fatalf("got %v, %v", r, err)
	}
	if err := s.SetAliasBehaviour("chat", types.AliasBehaviour{Check: true}); err == nil {
		t.Error("stored a behaviour that does not compile")
	}
	must(t, s.DeleteAlias("chat", "m1"))
	if r, _ := s.AliasRules("chat"); r == nil {
		t.Error("lost while the alias still had a model")
	}
	must(t, s.DeleteAlias("chat", "m2"))
	must(t, s.AddAlias("chat", "m1"))
	if r, _ := s.AliasRules("chat"); r != nil {
		t.Error("a new alias took over the behaviour of the old one")
	}
	must(t, s.SetAliasBehaviour("chat", b))
	must(t, s.SetAliasBehaviour("chat", types.AliasBehaviour{}))
	if r, _ := s.AliasRules("chat"); r != nil {
		t.Error("not cleared")
	}
}

// A behaviour that cannot be read must stop requests, not let them through
// without it.
func TestAliasBehaviour_UnreadableIsAnError(t *testing.T) {
	s := aliasTestState(t)
	must(t, s.AddAlias("chat", "m1"))
	for _, config := range []string{`{`, `{"check":true}`} {
		if _, err := s.db.Exec(`INSERT OR REPLACE INTO alias_behaviour (alias, config) VALUES ('chat', ?)`, config); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AliasRules("chat"); err == nil {
			t.Errorf("%s: no error", config)
		}
	}
}

func TestAliasScopedKey(t *testing.T) {
	s := aliasTestState(t)
	must(t, s.AddAlias("chat-bot", "m1"))
	key := func(raw string, models ...string) string {
		must(t, s.AddAPIKey(APIKey{Label: raw, Owner: "ann", KeyHash: HashSecret(raw), Scope: KeyScope{Models: models}}))
		return raw
	}
	try := func(key, asked, model string) bool {
		got, _ := s.AuthorizeModels(key, "", "", asked, []string{model}, nil)
		return len(got) == 1
	}
	named := key("sk-named", "chat-bot")
	if !try(named, "chat-bot", "m1") {
		t.Error("refused through its alias")
	}
	if try(named, "m1", "m1") || try(named, "", "m1") || try(named, "any", "m1") {
		t.Error("reached the model without the alias")
	}
	if got := s.ScopeAliases(named); len(got) != 1 || got[0] != "chat-bot" {
		t.Errorf("ScopeAliases = %v", got)
	}
	if pattern := key("sk-pattern", "chat-*"); try(pattern, "chat-bot", "m1") || len(s.ScopeAliases(pattern)) != 0 {
		t.Error("a pattern over models came to cover an alias")
	}
}

func TestAliasBehaviour_Page(t *testing.T) {
	a := tokenPortal(t)
	must(t, a.state.AddAlias("triage", "m"))
	secret := giveToken(t, a, "root", "ci", "alias.manage")
	form := url.Values{
		"alias": {"triage"}, "instructions": {"Sort <mail>.\r\nBe brief."},
		"temperature": {"0"}, "temperature_fixed": {"1"}, "reasoning_effort": {"low"},
		"defaults": {"seed = 42\n\nstop = [\"a\", \"b\"]"},
		"format":   {"labels"}, "labels": {"billing\r\nother\r\n"}, "check": {"1"}, "retries": {"2"},
	}
	if w := call(a, "POST", "/portal/model-aliases/behaviour", secret, form); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	b, err := a.state.aliasBehaviour("triage")
	must(t, err)
	got, _ := json.Marshal(b)
	want := `{"instructions":"Sort \u003cmail\u003e.\nBe brief.","defaults":{"reasoning_effort":"low","seed":42,"stop":["a","b"]},"fixed":{"temperature":0},"labels":["billing","other"],"check":true,"retries":2}`
	if string(got) != want {
		t.Errorf("stored %s\nwant   %s", got, want)
	}

	page := func(user string) *httptest.ResponseRecorder {
		r := requestAs(t, a, user)
		r.URL.Path, r.URL.RawQuery = "/portal/aliases", "alias=triage"
		w := httptest.NewRecorder()
		a.handleAliasPage(w, r)
		return w
	}
	html := page("root").Body.String()
	for _, want := range []string{"Sort &lt;mail&gt;.", "seed = 42", `value="labels" selected`, "billing\nother", `name="temperature_fixed" value="1" checked`} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q", want)
		}
	}

	for name, bad := range map[string]url.Values{
		"no such alias": {"alias": {"nope"}, "instructions": {"x"}},
		"bad line":      {"alias": {"triage"}, "defaults": {"seed"}},
		"bad schema":    {"alias": {"triage"}, "format": {"schema"}, "schema": {"{"}},
		"no labels":     {"alias": {"triage"}, "format": {"labels"}},
	} {
		if w := call(a, "POST", "/portal/model-aliases/behaviour", secret, bad); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if after, _ := a.state.aliasBehaviour("triage"); after.Instructions == "" {
		t.Error("a refused form changed the alias")
	}
}

// What the page shows has to come back as what was stored.
func TestSettingTextRoundTrips(t *testing.T) {
	for _, raw := range []string{`1`, `"low"`, `"1"`, `"true"`, `true`, `{"a":1}`, `["x"]`, `"a b"`} {
		if got := string(settingValue(settingText(json.RawMessage(raw)))); got != raw {
			t.Errorf("%s came back as %s", raw, got)
		}
	}
}
