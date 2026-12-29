package admin

import (
	"context"
	"testing"
	"time"
)

func TestKeyWithdrawn(t *testing.T) {
	a := newTestAdmin(t)
	addTestUser(t, a, "root", "admin")
	addTestUser(t, a, "bob", "member")
	add := func(label string, expires time.Time) string {
		h := HashSecret("sk-" + label)
		if err := a.state.AddAPIKey(APIKey{KeyHash: h, Label: label, Owner: "bob", Priority: "normal", CreatedAt: time.Now(), ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
		return h
	}
	kept, revoked, old := add("kept", time.Time{}), add("revoked", time.Time{}), add("old", time.Now().Add(-time.Minute))
	check := func(when, hash string, want bool) {
		t.Helper()
		for range 2 { // the second may come from the cache
			if got := a.state.KeyWithdrawn(hash); got != want {
				t.Errorf("%s: %v, want %v", when, got, want)
			}
			a.state.ValidAPIKey("sk-kept")
		}
	}
	check("good key", kept, false)
	check("expired", old, true)
	check("before revoking", revoked, false)
	if err := a.state.RevokeAPIKey("bob", revoked, false); err != nil {
		t.Fatal(err)
	}
	check("revoked", revoked, true)
	if err := a.state.SetDisabledBy("bob", true, "root"); err != nil {
		t.Fatal(err)
	}
	check("owner disabled", kept, true)
	a.state.db.Close()
	a.state.invalidate()
	if a.state.KeyWithdrawn(kept) {
		t.Error("a database that can't be read withdrew a key")
	}
}

func TestRefuseLinkLocal(t *testing.T) {
	for addr, refused := range map[string]bool{
		"169.254.169.254:80": true, "[::ffff:169.254.169.254]:80": true, "[fe80::1%eth0]:80": true,
		"[fd00:ec2::254]:80": true, "[fd20:ce::254]:80": true, "100.100.100.200:80": true,
		"192.168.1.5:80": false, "[fd00::1]:443": false, "100.100.100.201:80": false,
	} {
		if got := refuseLinkLocal(context.Background(), "tcp", addr, nil) != nil; got != refused {
			t.Errorf("%s refused: %v", addr, got)
		}
	}
}
