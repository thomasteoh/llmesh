package admin

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A refused form names the field it was refused for, which is how the page's
// script knows where to point.
func TestRefusedFormNamesItsField(t *testing.T) {
	a := adminWithUser(t, "alice", "admin")
	if err := a.state.AddAliasWithPriority("fast", "m1", 0); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		h     http.HandlerFunc
		form  url.Values
		field string
	}{
		{"key without a label", a.handleAPIKeyCreate, url.Values{}, "label"},
		{"key for nobody", a.handleAPIKeyCreate, url.Values{"label": {"x"}, "for_user": {"nobody"}}, "for_user"},
		{"client without a name", a.handleClientTokenCreate, url.Values{}, "name"},
		{"token without a name", a.handlePortalTokenCreate, url.Values{}, "name"},
		{"token without permissions", a.handlePortalTokenCreate, url.Values{"name": {"x"}, "expires_days": {"7"}}, "perm"},
		{"webhook without an address", a.handleWebhookSave, url.Values{"name": {"x"}}, "url"},
		{"optimization out of range", a.handleOptimizationUpdate, url.Values{"reqopt.max_wait_seconds": {"999"}}, "reqopt.max_wait_seconds"},
		{"short line beginning", a.handleOptimizationUpdate, url.Values{"drop_system_lines": {"ab"}}, "drop_system_lines"},
		{"pricing", a.handleModelPricingUpdate, url.Values{"model": {"m1"}, "output_rate": {"lots"}}, "output_rate"},
		{"passwords that differ", a.handleChangePassword, url.Values{"new": {"a"}, "confirm": {"b"}}, "confirm"},
		{"policy", a.handlePolicySave, url.Values{"policy": {"{"}}, "policy"},
		{"replay without a draft", a.handleSimulate, url.Values{"replay": {"1"}}, "draft"},
		{"team id", a.handleTeamCreate, url.Values{"id": {"No Spaces"}}, "id"},
		{"alias tier", a.handleModelAliasCreate, url.Values{"alias": {"a"}, "model": {"m"}, "tier": {"-1"}}, "tier"},
		{"alias temperature", a.handleAliasBehaviour, url.Values{"alias": {"fast"}, "temperature": {"99"}}, "temperature"},
		{"alias other setting", a.handleAliasBehaviour, url.Values{"alias": {"fast"}, "fixed": {"nonsense = 1"}}, "fixed"},
		{"alias schema", a.handleAliasBehaviour, url.Values{"alias": {"fast"}, "format": {"schema"}, "schema": {"[]"}}, "schema"},
		{"budget", a.handleOwnerBudget, url.Values{"owner": {"alice"}, "month_cost": {"lots"}}, "month_cost"},
		// Nothing wrong, so nothing named.
		{"a good key", a.handleAPIKeyCreate, url.Values{"label": {"good"}}, ""},
		{"a good setting", a.handleOptimizationUpdate, url.Values{"reqopt.max_wait_seconds": {"5"}}, ""},
	} {
		w := portalPost(t, a, c.h, "alice", "/portal/x", c.form, true)
		if got := w.Header().Get(portalFieldHeader); got != c.field {
			t.Errorf("%s: field %q, want %q", c.name, got, c.field)
		}
	}
}

// When the answer to a create is lost, the person tries again and is told that
// the name is taken. That has to say what became of the secret.
func TestTakenNameExplainsUnseenSecret(t *testing.T) {
	a := adminWithUser(t, "alice", "admin")
	for _, c := range []struct {
		name, remedy string
		h            http.HandlerFunc
		form         url.Values
		age          string
	}{
		{"key", "revoke it and create it again", a.handleAPIKeyCreate, url.Values{"label": {"agent"}},
			`UPDATE api_keys SET created_at = '2020-01-01T00:00:00Z'`},
		{"client", "revoke it and create it again", a.handleClientTokenCreate, url.Values{"name": {"mac"}},
			`UPDATE client_tokens SET created_at = '2020-01-01T00:00:00Z'`},
		{"portal token", "revoke it and create it again", a.handlePortalTokenCreate,
			url.Values{"name": {"cron"}, "expires_days": {"7"}, "perm": {"key.view.own"}},
			`UPDATE portal_tokens SET created_at = '2020-01-01T00:00:00Z'`},
		{"webhook", "make a new signing secret", a.handleWebhookSave,
			url.Values{"name": {"ops"}, "url": {"https://example.com/x"}, "format": {FormatJSON}, "event": {EventClientOffline}},
			`UPDATE webhooks SET created_at = 0`},
	} {
		first := portalPost(t, a, c.h, "alice", "/portal/x", c.form, true).Body.String()
		if strings.Contains(first, c.remedy) {
			t.Errorf("%s: the first create was already told the name is taken", c.name)
		}
		if again := portalPost(t, a, c.h, "alice", "/portal/x", c.form, true).Body.String(); !strings.Contains(again, c.remedy) {
			t.Errorf("%s: nothing says how to recover the unseen secret", c.name)
		}
		if _, err := a.state.db.Exec(c.age); err != nil {
			t.Fatal(err)
		}
		if later := portalPost(t, a, c.h, "alice", "/portal/x", c.form, true).Body.String(); strings.Contains(later, c.remedy) {
			t.Errorf("%s: an old name is explained as if it had just been created", c.name)
		}
	}
	if got := unseenSecret(time.Now().Add(time.Hour), "x"); got != "" {
		t.Errorf("a time in the future: %q", got)
	}
}
