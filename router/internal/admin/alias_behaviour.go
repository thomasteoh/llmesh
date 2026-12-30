package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"llmesh/pkg/types"
	"llmesh/router/internal/behaviour"
)

// aliasBehaviourSchema stores what an alias does besides choosing a model, as
// JSON. It goes with the alias's last model, so that a new alias of the same
// name starts plain.
const aliasBehaviourSchema = `
	CREATE TABLE IF NOT EXISTS alias_behaviour (
		alias  TEXT PRIMARY KEY,
		config TEXT NOT NULL
	);
	CREATE TRIGGER IF NOT EXISTS alias_behaviour_gone AFTER DELETE ON model_aliases
	WHEN NOT EXISTS (SELECT 1 FROM model_aliases WHERE alias = OLD.alias) BEGIN
		DELETE FROM alias_behaviour WHERE alias = OLD.alias;
	END;`

// aliasRules is a stored behaviour, or why it cannot be used.
type aliasRules struct {
	rules *behaviour.Rules
	err   error
}

func (s *State) allAliasRules() (map[string]aliasRules, error) {
	c := s.cached()
	if cached := c.aliasRules.Load(); cached != nil {
		return *cached, nil
	}
	rows, err := s.db.Query(`SELECT alias, config FROM alias_behaviour`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]aliasRules{}
	for rows.Next() {
		var alias, config string
		if err := rows.Scan(&alias, &config); err != nil {
			return nil, err
		}
		var b types.AliasBehaviour
		if err := json.Unmarshal([]byte(config), &b); err != nil {
			out[alias] = aliasRules{err: err}
			continue
		}
		r, err := behaviour.Compile(b)
		out[alias] = aliasRules{rules: r, err: err}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.aliasRules.Store(&out)
	return out, nil
}

// AliasRules returns what an alias does to its requests, nil if it only
// chooses a model. An error means that it does something which cannot be
// worked out, so a request must not go ahead without it.
func (s *State) AliasRules(alias string) (*behaviour.Rules, error) {
	all, err := s.allAliasRules()
	if err != nil {
		return nil, err
	}
	return all[alias].rules, all[alias].err
}

// SetAliasBehaviour replaces what an existing alias does; the zero value makes
// it only choose a model.
func (s *State) SetAliasBehaviour(alias string, b types.AliasBehaviour) error {
	if !s.isAlias(alias) {
		return fmt.Errorf("there is no alias %q", alias)
	}
	if _, err := behaviour.Compile(b); err != nil {
		return err
	}
	if behaviour.IsZero(b) {
		_, err := s.db.Exec(`DELETE FROM alias_behaviour WHERE alias = ?`, alias)
		return err
	}
	config, err := json.Marshal(b)
	if err != nil {
		return err
	}
	// Only while the alias exists: it may have been removed since the check.
	_, err = s.db.Exec(`INSERT INTO alias_behaviour (alias, config)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM model_aliases WHERE alias = ?)
		ON CONFLICT (alias) DO UPDATE SET config = excluded.config`, alias, string(config), alias)
	return err
}

// aliasBehaviour reads the stored form, for editing.
func (s *State) aliasBehaviour(alias string) (b types.AliasBehaviour, err error) {
	var config string
	err = s.db.QueryRow(`SELECT config FROM alias_behaviour WHERE alias = ?`, alias).Scan(&config)
	if errors.Is(err, sql.ErrNoRows) {
		return b, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(config), &b)
	}
	return b, err
}

// aliasTags says in a word or two each what an alias does, for the list.
func (s *State) aliasTags(alias string) []string {
	r, err := s.AliasRules(alias)
	if err != nil {
		return []string{"not set up correctly"}
	}
	if r == nil {
		return nil
	}
	var out []string
	if r.Instructions != "" {
		out = append(out, "instructions")
	}
	if len(r.Defaults)+len(r.Fixed) > 0 {
		out = append(out, "settings")
	}
	format := ""
	switch {
	case len(r.Labels) > 0:
		format = "labels"
	case len(r.Schema) > 0:
		format = "JSON format"
	}
	if format != "" {
		if r.Checks() {
			format += ", checked"
		}
		out = append(out, format)
	}
	return out
}

// commonSettings have a field of their own on the page. The rest are written
// one to a line.
var commonSettings = []struct{ Name, Label, Hint string }{
	{"temperature", "Temperature", "0 is steadiest"},
	{"top_p", "Top P", "0 to 1"},
	{"max_tokens", "Longest answer (tokens)", "callers can ask for less, even when fixed"},
	{"reasoning_effort", "Reasoning effort", "low, medium or high; not every model takes it"},
}

type aliasSettingView struct {
	Name, Label, Hint, Value string
	Fixed                    bool
}

type aliasPageData struct {
	basePage
	Alias         string
	Models        []string
	Behaviour     types.AliasBehaviour
	Common        []aliasSettingView
	OtherDefaults string
	OtherFixed    string
	SettingNames  string
	Schema        string
	Labels        string
	Format        string // "", "labels" or "schema"
	MaxRetries    int
	FormError     string
}

// handleAliases lists the aliases for anyone signed in, and with ?alias= opens
// one for whoever may change it.
func (a *Admin) handleAliases(w http.ResponseWriter, r *http.Request) {
	if !r.URL.Query().Has("alias") {
		a.renderAliases(w, r, "")
		return
	}
	if !a.canDo(r, "alias.manage") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	a.renderAliasPage(w, r, r.URL.Query().Get("alias"), "")
}

func (a *Admin) renderAliases(w http.ResponseWriter, r *http.Request, formErr string) {
	models := a.dashboardModels(r)
	a.render(w, "aliases", AliasesPage{
		basePage:         a.newBasePage("aliases", ctxGetUser(r), r),
		AliasChains:      models.AliasChains,
		Models:           models.Models,
		CanManageAliases: a.canDo(r, "alias.manage"),
		FormError:        formErr,
	})
}

// renderAliasPage shows what is stored for an alias. formErr is why a change to
// it was refused; the page's script puts back what had been typed.
func (a *Admin) renderAliasPage(w http.ResponseWriter, r *http.Request, alias, formErr string) {
	models, ok := a.state.AliasMap()[alias]
	if !ok {
		http.NotFound(w, r)
		return
	}
	d := aliasPageData{
		basePage:     a.newBasePage("alias", ctxGetUser(r), r),
		Alias:        alias,
		Models:       models,
		SettingNames: strings.Join(behaviour.SettingNames(), ", "),
		MaxRetries:   behaviour.MaxRetries,
		FormError:    formErr,
	}
	b, err := a.state.aliasBehaviour(alias)
	if err == nil {
		_, err = behaviour.Compile(b)
	}
	if err != nil && formErr == "" {
		d.FormError = "Requests to this alias are refused until this is fixed: " + err.Error()
	}
	d.Behaviour = b
	common := map[string]bool{}
	for _, c := range commonSettings {
		common[c.Name] = true
		v := aliasSettingView{Name: c.Name, Label: c.Label, Hint: c.Hint}
		if raw, ok := b.Fixed[c.Name]; ok {
			v.Value, v.Fixed = settingText(raw), true
		} else if raw, ok := b.Defaults[c.Name]; ok {
			v.Value = settingText(raw)
		}
		d.Common = append(d.Common, v)
	}
	d.OtherDefaults, d.OtherFixed = settingLines(b.Defaults, common), settingLines(b.Fixed, common)
	d.Labels = strings.Join(b.Labels, "\n")
	switch {
	case len(b.Labels) > 0:
		d.Format = "labels"
	case len(b.Schema) > 0:
		d.Format = "schema"
		d.Schema = string(b.Schema)
		var v any
		if json.Unmarshal(b.Schema, &v) == nil {
			pretty, _ := json.MarshalIndent(json.RawMessage(b.Schema), "", "  ")
			d.Schema = string(pretty)
		}
	}
	a.render(w, "alias", d)
}

// settingText shows a value the way settingValue reads it back.
func settingText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil && string(settingValue(s)) == string(raw) {
		return s
	}
	return string(raw)
}

// settingValue reads a value as JSON where it is, and as plain text otherwise.
func settingValue(s string) json.RawMessage {
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	b, _ := json.Marshal(s)
	return b
}

func settingLines(set map[string]json.RawMessage, except map[string]bool) string {
	var lines []string
	for name, v := range set {
		if !except[name] {
			lines = append(lines, name+" = "+settingText(v))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func parseSettingLines(text string, into map[string]json.RawMessage) error {
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			return fmt.Errorf("%q is not in the form name = value", line)
		}
		if _, twice := into[name]; twice {
			return fmt.Errorf("%s is set twice", name)
		}
		into[name] = settingValue(value)
	}
	return nil
}

func aliasBehaviourFromForm(form url.Values) (types.AliasBehaviour, error) {
	b := types.AliasBehaviour{
		Instructions: strings.TrimSpace(strings.ReplaceAll(form.Get("instructions"), "\r\n", "\n")),
		Defaults:     map[string]json.RawMessage{},
		Fixed:        map[string]json.RawMessage{},
	}
	for _, c := range commonSettings {
		v := strings.TrimSpace(form.Get(c.Name))
		if v == "" {
			continue
		}
		if form.Get(c.Name+"_fixed") != "" {
			b.Fixed[c.Name] = settingValue(v)
		} else {
			b.Defaults[c.Name] = settingValue(v)
		}
	}
	if err := parseSettingLines(form.Get("defaults"), b.Defaults); err != nil {
		return b, inField("defaults", err)
	}
	if err := parseSettingLines(form.Get("fixed"), b.Fixed); err != nil {
		return b, inField("fixed", err)
	}
	switch format := form.Get("format"); format {
	case "":
		return b, nil
	case "labels":
		for _, l := range strings.Split(form.Get("labels"), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				b.Labels = append(b.Labels, l)
			}
		}
		if len(b.Labels) == 0 {
			return b, inField("labels", errors.New("list at least one label"))
		}
	case "schema":
		b.Schema = json.RawMessage(strings.TrimSpace(form.Get("schema")))
		if !json.Valid(b.Schema) {
			return b, inField("schema", errors.New("the schema is not valid JSON"))
		}
	default:
		return b, fmt.Errorf("format must be labels, schema or blank, not %q", format)
	}
	if b.Check = form.Get("check") != ""; b.Check {
		if v := strings.TrimSpace(form.Get("retries")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return b, inField("retries", errors.New("retries must be a whole number"))
			}
			b.Retries = n
		}
	}
	return b, nil
}

// inAliasField finds which field a behaviour was refused for, by checking each
// part on its own. An error no single part explains is left as it is.
func inAliasField(b types.AliasBehaviour, err error) error {
	refused := func(part types.AliasBehaviour) bool {
		_, e := behaviour.Compile(part)
		return e != nil
	}
	for _, c := range commonSettings {
		for _, set := range []map[string]json.RawMessage{b.Fixed, b.Defaults} {
			if v, ok := set[c.Name]; ok && refused(types.AliasBehaviour{Defaults: map[string]json.RawMessage{c.Name: v}}) {
				return inField(c.Name, err)
			}
		}
	}
	switch {
	case refused(types.AliasBehaviour{Instructions: b.Instructions}):
		return inField("instructions", err)
	case refused(types.AliasBehaviour{Defaults: b.Defaults}):
		return inField("defaults", err)
	case refused(types.AliasBehaviour{Defaults: b.Fixed}):
		return inField("fixed", err)
	case b.Retries < 0 || b.Retries > behaviour.MaxRetries:
		return inField("retries", err)
	case refused(types.AliasBehaviour{Labels: b.Labels}):
		return inField("labels", err)
	case refused(types.AliasBehaviour{Schema: b.Schema}):
		return inField("schema", err)
	}
	return err
}

func (a *Admin) handleAliasBehaviour(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	alias := strings.TrimSpace(r.FormValue("alias"))
	b, err := aliasBehaviourFromForm(r.PostForm)
	if err == nil {
		if err = a.state.SetAliasBehaviour(alias, b); err != nil {
			err = inAliasField(b, err)
		}
	}
	if err != nil {
		if _, token := w.(*tokenResponse); token || !a.state.isAlias(alias) {
			http.Error(w, "could not save: "+err.Error(), http.StatusBadRequest)
			return
		}
		atFieldOf(w, err)
		a.renderAliasPage(w, r, alias, "Not saved: "+err.Error())
		return
	}
	// The instructions may be long, or not for everyone who reads the log.
	what := strings.Join(a.state.aliasTags(alias), ", ")
	if what == "" {
		what = "none"
	}
	a.audit(r, "alias.behaviour", alias+": "+what)
	redirectOrRefresh(w, r, "/portal/aliases?alias="+url.QueryEscape(alias))
}
