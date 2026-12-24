package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
	"llmesh/router/internal/queue"
)

// The scheduler reads a client's reserved slots while a save is in progress.
// Sharing one map between them crashes the router.
func TestSharingSaveDoesNotTouchLiveMap(t *testing.T) {
	a := newTestAdmin(t)
	addTestUser(t, a, "bob", "member")
	a.state.AddClientToken(ClientToken{Name: "box", Owner: "bob", TokenHash: "h1", CreatedAt: time.Now()})
	if err := a.state.SetClientSharing("h1", authz.Sharing{Mode: authz.ShareOpen, ReservedSlots: map[string]int{"*": 1}}); err != nil {
		t.Fatal(err)
	}
	live := a.state.ClientSharing("h1").ReservedSlots

	// A rejected save changes nothing.
	postAs(t, a, "bob", "/portal/clients/sharing", url.Values{"token_hash": {"h1"}, "mode": {"shared"},
		"per_requester_max": {"-1"}, "reserved_default": {"7"}}, a.handleClientSharing)
	if got := a.state.ClientSharing("h1").ReservedSlots["*"]; got != 1 {
		t.Errorf("a rejected save left %d slots reserved, want 1", got)
	}

	// An accepted one replaces the map rather than writing into it.
	postAs(t, a, "bob", "/portal/clients/sharing", url.Values{"token_hash": {"h1"}, "mode": {"shared"},
		"reserved_default": {"3"}}, a.handleClientSharing)
	if got := a.state.ClientSharing("h1").ReservedSlots["*"]; got != 3 {
		t.Errorf("%d slots reserved after saving, want 3", got)
	}
	if live["*"] != 1 {
		t.Error("the map a scheduler could be reading was written to")
	}

	// The hub writes to the map it is given.
	a.state.ReservedSlotsFor("h1")["m"] = 9
	if _, ok := a.state.ClientSharing("h1").ReservedSlots["m"]; ok {
		t.Error("the hub was handed the cached map")
	}
}

// rotatingProvider retires each refresh token once it is spent.
type rotatingProvider struct {
	current      string
	n            int
	failUserinfo bool
	role         string
}

func (p *rotatingProvider) start(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.PostForm.Get("grant_type") == "refresh_token" && r.PostForm.Get("refresh_token") != p.current {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		p.n++
		p.current = fmt.Sprintf("rt-%d", p.n)
		json.NewEncoder(w).Encode(map[string]string{"access_token": "at_test", "refresh_token": p.current})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if p.failUserinfo {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(zitadelDoc("s1", "alice", p.role))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// A provider outage between the token and userinfo calls must not cost the
// account its rotated refresh token.
func TestRevalidationKeepsRotatedToken(t *testing.T) {
	p := &rotatingProvider{role: "llmesh-user"}
	srv := p.start(t)
	policy := zitadelSyncPolicy()
	policy.GroupsClaim, policy.TeamMap, policy.AttrMap = "", nil, nil
	a, _ := oidcPolicyAdmin(t, zitadelDoc("s1", "alice", "llmesh-user"), policy)
	addTestUser(t, a, "root", "admin")
	a.oauthOverrides[providerOIDC] = oauthEndpoints{srv.URL + "/a", srv.URL + "/token", srv.URL + "/userinfo"}
	if rr := oidcSignIn(t, a); rr.Code != http.StatusFound {
		t.Fatalf("sign-in: %d", rr.Code)
	}

	p.failUserinfo = true
	a.revalidateOIDC(context.Background())
	if got := a.state.oidcRefreshToken("alice"); got != p.current {
		t.Errorf("stored token %q, provider expects %q", got, p.current)
	}
	p.failUserinfo = false
	a.revalidateOIDC(context.Background())
	if u, _ := a.state.LookupUser("alice"); u.Disabled {
		t.Error("an outage at the provider disabled the account")
	}

	// A token issued by a sign-in since then is not overwritten.
	a.state.SetOIDCRefreshToken("alice", "newer")
	a.state.rotateOIDCRefreshToken("alice", "older", "stale")
	if got := a.state.oidcRefreshToken("alice"); got != "newer" {
		t.Errorf("stored token = %q, want the newer one kept", got)
	}
}

func TestQueueCancelEndsTheRequest(t *testing.T) {
	a := newTestAdmin(t)
	a.queue = queue.New()
	addTestUser(t, a, "root", "admin")
	a.queue.Push(types.InferenceRequest{ID: "r1", Owner: "bob", Model: "m"})
	var failed []string
	a.SetRequestFailer(func(id, reason string) { failed = append(failed, id+": "+reason) })

	for i := 0; i < 2; i++ { // the second finds nothing queued
		postAs(t, a, "root", "/portal/queue/cancel", url.Values{"request_id": {"r1"}}, a.handleQueueCancel)
	}
	if len(failed) != 1 || !strings.HasPrefix(failed[0], "r1: ") {
		t.Errorf("callers told: %q, want r1 once", failed)
	}
	log, _ := a.state.GetAuditLog(10)
	if len(log) != 1 || log[0].Action != "queue.cancel" || !strings.Contains(log[0].Target, "owner=bob") {
		t.Errorf("audit log: %+v", log)
	}
}

func TestUpdateUserKeepsConcurrentDisable(t *testing.T) {
	a := newTestAdmin(t)
	addTestUser(t, a, "bob", "member")
	lost := 0
	for i := 0; i < 100; i++ {
		a.state.UpdateUser("bob", func(u *User) { u.Disabled = false })
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			a.state.UpdateUser("bob", func(u *User) { u.OIDCLabel = "x" })
		}()
		go func() { defer wg.Done(); a.state.SetDisabledBy("bob", true, "oidc") }()
		wg.Wait()
		if u, _ := a.state.LookupUser("bob"); !u.Disabled || a.state.DisabledBy("bob") != "oidc" {
			lost++
		}
	}
	if lost > 0 {
		t.Errorf("a concurrent update undid %d of 100 disables", lost)
	}
}

// An unreadable legacy state file must not look like a new install, which
// offers the first visitor the owner account.
func TestLoadStateUnreadableLegacyFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, []byte(`{"users":[{"username":"root","password_hash":"x","role":"admin"}]}`), 0); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadState(p); err == nil {
		t.Fatalf("started with an unreadable legacy state file; NeedsSetup=%v", s.NeedsSetup())
	}
}

func TestAuthTokenSpentOnce(t *testing.T) {
	double := 0
	for i := 0; i < 2000; i++ {
		s := newAuthTokenStore()
		tok := s.issue("bob", purposeLogin, "bob@example.com", time.Minute)
		var n atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, ok := s.consume(tok, purposeLogin); ok {
					n.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if n.Load() != 1 {
			double++
		}
	}
	if double > 0 {
		t.Errorf("%d of 2000 links worked more than once", double)
	}
}

// A database error must not read as "no such user" (a plain member) or "no
// sharing setting" (open to everyone), and must not be remembered.
func TestAccessReadFailureIsNotADefault(t *testing.T) {
	s := newTestState(t)
	s.AddUser(User{Username: "bob", Role: "member"})
	s.AddClientToken(ClientToken{Name: "box", Owner: "bob", TokenHash: "h1", CreatedAt: time.Now()})
	s.SetClientSharing("h1", authz.Sharing{Mode: authz.ShareIdle})
	s.invalidate()

	for _, q := range []string{`ALTER TABLE users RENAME TO users_x`, `ALTER TABLE client_tokens RENAME TO tokens_x`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if subj, err := s.keySubject("bob"); err == nil || errors.Is(err, errNotFound) || len(subj.Bindings) != 0 {
		t.Errorf("subject with users unreadable: %+v, %v", subj, err)
	}
	s.cachedSubject("bob")
	if sh := s.ClientSharing("h1"); sh == nil || sh.Mode != authz.SharePrivate {
		t.Errorf("sharing with the table unreadable: %+v, want private", sh)
	}
	if err := s.SetClientReservedSlots("h1", "m", 1); err == nil {
		t.Error("a setting that could not be read was overwritten")
	}
	for _, q := range []string{`ALTER TABLE users_x RENAME TO users`, `ALTER TABLE tokens_x RENAME TO client_tokens`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if sh := s.ClientSharing("h1"); sh == nil || sh.Mode != authz.ShareIdle {
		t.Errorf("the failure was remembered: %+v", sh)
	}
	if subj, err := s.cachedSubject("bob"); err != nil || len(subj.Bindings) != 1 {
		t.Errorf("the failure was remembered: %+v", subj)
	}
	if subj, err := s.keySubject("ghost"); err != nil || len(subj.Bindings) != 1 {
		t.Errorf("a key from before accounts existed lost its member rights: %+v, %v", subj, err)
	}
}
