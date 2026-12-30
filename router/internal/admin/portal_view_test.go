package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"llmesh/router/internal/authz"
	"llmesh/router/internal/hub"
)

func TestContextWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes [][2]int // configured, trained
		want  contextWindow
	}{
		{"nothing reported", [][2]int{{0, 0}}, contextWindow{}},
		{"room above the configured window", [][2]int{{32768, 131072}}, contextWindow{Size: "32,768", Trained: "131,072"}},
		{"configured to the training limit", [][2]int{{131072, 131072}}, contextWindow{Size: "131,072"}},
		{"no training limit known", [][2]int{{200000, 0}}, contextWindow{Size: "200,000"}},
		{"only the training limit known", [][2]int{{0, 4096}}, contextWindow{Trained: "4,096"}},
		{"workers differ", [][2]int{{65536, 262144}, {131072, 262144}},
			contextWindow{Size: "131,072", Min: "65,536", Trained: "262,144"}},
		{"one worker silent", [][2]int{{0, 0}, {512, 0}}, contextWindow{Size: "512"}},
	} {
		var c contextRange
		for _, s := range tc.sizes {
			c.add(s[0], s[1])
		}
		if got := c.view(); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestBuildClientModelRows_Context(t *testing.T) {
	rows := buildClientModelRows([]hub.ConnectedClientInfo{
		{Name: "box", Models: []string{"llama3", "qwen"}, ModelContextSizes: map[string]int{"llama3": 8192},
			ModelContextTrainSizes: map[string]int{"llama3": 131072}},
		{Name: "box", Models: []string{"llama3"}, ModelContextSizes: map[string]int{"llama3": 8192}},
	}, nil, nil)

	if r := findModel(t, rows, "llama3"); r.Conns != 2 || r.Context != (contextWindow{Size: "8,192", Trained: "131,072"}) {
		t.Errorf("llama3 = %d conns, %+v", r.Conns, r.Context)
	}
	if r := findModel(t, rows, "qwen"); r.Conns != 1 || r.Context != (contextWindow{}) {
		t.Errorf("qwen = %d conns, %+v; an unreported size must stay unknown", r.Conns, r.Context)
	}
}

// dialModel connects a two-slot worker serving one model with a known window.
func dialModel(t *testing.T, h *hub.Hub, name, owner, tokenHash, model string, ctx int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeWS(w, r, name, owner, tokenHash, nil)
	}))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(map[string]any{"type": "register", "max_concurrent": 2, "version": "1.0.0",
		"models": []any{map[string]any{"name": model, "context_size": ctx, "modalities": []string{"text"}}}}); err != nil {
		t.Fatal(err)
	}
}

// Members read this list instead of asking /v1/models, so it must hold what
// their requests can reach and nothing about what they cannot: not a model a
// policy denies them, not one on a machine kept private, and no client names.
func TestDashboardModels_ShowEachViewerTheirOwn(t *testing.T) {
	a, h := dashboardFixture(t) // alice's gpu-box serves llama3, alias fast
	a.state.AddUser(User{Username: "bob", Role: "member"})
	for _, m := range []string{"secret-model", "paid-model"} {
		hash := "hash-" + m
		a.state.AddClientToken(ClientToken{Name: "box-" + m, Owner: "alice", TokenHash: hash})
		dialModel(t, h, "box-"+m, "alice", hash, m, 4096)
	}
	waitFor(t, func() bool { return len(h.ActiveModels()) == 3 })
	if err := a.state.SetClientSharing("hash-secret-model", authz.Sharing{Mode: "private"}); err != nil {
		t.Fatal(err)
	}
	if err := a.state.SavePolicy(authz.Policy{ID: "no-paid", Effect: authz.Deny, Enabled: true, Actions: []string{"model.use"},
		Subject:  authz.SubjectMatcher{IDs: []string{"user:bob", "user:root"}},
		Resource: authz.ResourceMatcher{Type: "model", IDs: []string{"paid-model"}}}, "t"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.AddAliasWithPriority("fast", "paid-model", 1); err != nil {
		t.Fatal(err)
	}

	bob := getDashboard(t, a, "bob")
	if !strings.Contains(bob.ActiveModelsHTML, "llama3") || !strings.Contains(bob.ActiveModelsHTML, "2 of 2 slots free") {
		t.Errorf("bob does not see the model shared with him as ready:\n%s", bob.ActiveModelsHTML)
	}
	for _, hidden := range []string{"secret-model", "paid-model", "gpu-box", "alice"} {
		if strings.Contains(bob.ActiveModelsHTML+bob.AliasChainsHTML, hidden) {
			t.Errorf("bob was shown %q", hidden)
		}
	}
	// The dispatch map behind the aliases is a shared cache; narrowing it for
	// bob must not have narrowed it for everyone.
	if n := len(a.state.AliasTargets()["fast"]); n != 2 {
		t.Errorf("alias fast has %d targets after a member's visit, want 2", n)
	}

	alice := getDashboard(t, a, "alice").ActiveModelsHTML
	if !strings.Contains(alice, "secret-model") || !strings.Contains(alice, "4,096") {
		t.Errorf("alice does not see her own private machine's model and window:\n%s", alice)
	}

	// Whoever runs the router sees all of it, marked where it is closed to them.
	root := getDashboard(t, a, "root").ActiveModelsHTML
	for _, want := range []string{"secret-model", "not shared with you", "paid-model", "closed to you by a model access rule"} {
		if !strings.Contains(root, want) {
			t.Errorf("admin's list lacks %q:\n%s", want, root)
		}
	}
}

func TestSessionDevice(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0":                                                           "Firefox on Linux",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36 Edg/126.0":            "Edge on Windows",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile Safari/604.1": "Safari on iPhone",
		"curl/8.6.0": "curl/8.6.0",
	} {
		if got := (SessionInfo{UserAgent: ua}).Device(); got != want {
			t.Errorf("Device(%q) = %q, want %q", ua, got, want)
		}
	}
}
