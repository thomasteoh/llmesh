package admin

import (
	"testing"
	"time"

	"llmesh/pkg/types"
)

// addHistory records one request by owner at each of the times.
func addHistory(t *testing.T, s *State, owner string, times ...time.Time) {
	t.Helper()
	for _, at := range times {
		b := at.UTC().Truncate(time.Hour)
		must(t, s.AddUsageDelta(UsageDelta{Bucket: b, Owner: owner, KeyLabel: owner + "/k", Model: "m", Requests: 1, PromptTokens: 100}))
		p := PerfDelta{Bucket: b, Owner: owner, KeyLabel: owner + "/k", Model: "m", Client: "x/y"}
		p.Samples = 1
		must(t, s.AddPerfDelta(p))
		must(t, s.addAttempts([]types.Attempt{{At: at, RequestID: "r", Number: 1, Model: "m", Owner: owner, KeyLabel: owner + "/k", Outcome: types.OutcomeOK}}))
	}
}

// seen counts what a viewer limited to owners finds, by each route.
func seen(t *testing.T, s *State, owners []string) [6]int {
	t.Helper()
	from, to := time.Now().Add(-90*24*time.Hour), time.Now().Add(3*time.Hour)
	var n [6]int
	u, err := s.UsageTotals(from, to, owners)
	must(t, err)
	rows, err := s.QueryUsage(from, to, "model", false, owners)
	must(t, err)
	p, err := s.PerfTotals(from, to, owners)
	must(t, err)
	byClient, err := s.PerfByClient(from, to, owners)
	must(t, err)
	byModel, err := s.PerfByClientModel(from, to, owners)
	must(t, err)
	n[0], n[2], n[3], n[4] = int(u.Requests), int(p.Samples), int(byClient["x/y"].Samples), int(byModel["x/y"]["m"].Samples)
	for _, r := range rows {
		n[1] += int(r.Requests)
	}
	must(t, s.eachAttempt(attemptFilter{since: from, until: to, owners: owners}, "recent", 100, func(*types.Attempt) error { n[5]++; return nil }))
	return n
}

func all(n int) [6]int { return [6]int{n, n, n, n, n, n} }

func deleteUser(t *testing.T, s *State, name string) {
	t.Helper()
	must(t, s.SetDisabledBy(name, true, "root"))
	must(t, s.DeleteUser("root", name))
}

func TestReusedNameDoesNotSeeOldHistory(t *testing.T) {
	now := time.Now()
	old := []time.Time{now.Add(-48 * time.Hour), now.Add(-time.Second)}
	later := now.Add(time.Hour + time.Minute)
	for _, tc := range []struct {
		name, owner string
		create      func(*testing.T, *State)
		remove      func(*testing.T, *State)
	}{
		{"user", "bob",
			func(t *testing.T, s *State) { must(t, s.AddUser(User{Username: "bob", Role: "member"})) },
			func(t *testing.T, s *State) { deleteUser(t, s, "bob") }},
		{"single sign-on user", "bob",
			func(t *testing.T, s *State) {
				u, err := s.ProvisionOIDCUser("bob", "member", oauthIdentity{ID: "sub-1", Label: "bob"})
				must(t, err)
				if u.Username != "bob" {
					t.Fatalf("provisioned %q", u.Username)
				}
			},
			func(t *testing.T, s *State) { deleteUser(t, s, "bob") }},
		{"team", "team:lab",
			func(t *testing.T, s *State) { _, err := s.CreateTeam("lab", "", "", ""); must(t, err) },
			func(t *testing.T, s *State) { must(t, s.DeleteTeam("lab")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestState(t)
			must(t, s.AddUser(User{Username: "root", Role: "admin"}))
			tc.create(t, s)
			addHistory(t, s, tc.owner, old...)
			s.ledger.record(now, tc.owner, tc.owner+"/k", "m", tokenCount{prompt: 100})
			if got := seen(t, s, []string{tc.owner}); got != all(2) {
				t.Fatalf("the first holder sees %v, want their own 2", got)
			}
			tc.remove(t, s)
			tc.create(t, s)
			if got := seen(t, s, []string{tc.owner}); got != all(0) {
				t.Errorf("the new holder sees %v of the old one's", got)
			}
			if got := seen(t, s, nil); got != all(2) {
				t.Errorf("an admin sees %v, want all 2", got)
			}
			for _, sub := range []string{ownerSubject(tc.owner), keyUsageSubject(tc.owner, "k")} {
				if sp := s.spend(sub, nil); sp.MonthTokens != 0 {
					t.Errorf("%s starts with %d tokens spent", sub, sp.MonthTokens)
				}
			}
			must(t, s.loadLedger()) // as a restart does
			if sp := s.spend(ownerSubject(tc.owner), nil); sp.MonthTokens != 0 {
				t.Errorf("after a restart %d tokens are spent", sp.MonthTokens)
			}
			addHistory(t, s, tc.owner, later)
			if got := seen(t, s, []string{tc.owner, "someone"}); got != all(1) {
				t.Errorf("the new holder sees %v, want their own 1", got)
			}
		})
	}
}

// An account deleted before this was recorded leaves only its figures.
func TestReusedNameWithoutARecordOfDeletion(t *testing.T) {
	s := newTestState(t)
	addHistory(t, s, "bob", time.Now().Add(-48*time.Hour))
	must(t, s.AddUser(User{Username: "bob", Role: "member"}))
	if got := seen(t, s, []string{"bob"}); got != all(0) {
		t.Errorf("the new holder sees %v", got)
	}
	// Nothing of the old one's is in this hour, so the new one's shows at once.
	addHistory(t, s, "bob", time.Now().Add(time.Second))
	if got := seen(t, s, []string{"bob"}); got != all(1) {
		t.Errorf("the new holder sees %v, want their own 1", got)
	}
}

func TestFailedCreationKeepsBudgetUse(t *testing.T) {
	s := newTestState(t)
	must(t, s.AddUser(User{Username: "bob", Role: "member"}))
	_, err := s.CreateTeam("lab", "", "", "")
	must(t, err)
	for _, o := range []string{"bob", "team:lab"} {
		s.ledger.record(s.now(), o, o+"/k", "m", tokenCount{prompt: 7})
	}
	if s.AddUser(User{Username: "bob"}) == nil {
		t.Fatal("a duplicate user was created")
	}
	if _, err := s.CreateTeam("lab", "", "", ""); err == nil {
		t.Fatal("a duplicate team was created")
	}
	for _, o := range []string{"bob", "team:lab"} {
		if sp := s.spend(ownerSubject(o), nil); sp.MonthTokens != 7 {
			t.Errorf("%s: %d tokens counted, want 7", o, sp.MonthTokens)
		}
	}
}
