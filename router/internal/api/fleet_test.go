package api

import (
	"slices"
	"testing"

	"llmesh/pkg/types"
)

// tableFleet is clients with jobs, and pairings by "requester@client".
type tableFleet struct {
	clients []types.ClientSummary
	jobs    map[string][]types.JobRef
	pairs   map[string]types.Pairing
}

func (f tableFleet) Clients() []types.ClientSummary     { return f.clients }
func (f tableFleet) JobRefsOn(id string) []types.JobRef { return f.jobs[id] }
func (f tableFleet) Pair(owner string, c types.ClientSummary) types.Pairing {
	if p, ok := f.pairs[owner+"@"+c.ID]; ok {
		return p
	}
	return types.Pairing{Allowed: true, OwnerSide: owner == c.Owner, Reserved: c.OwnerSlots}
}

func (f tableFleet) view(owner string) fleet {
	return (&Handler{Fleet: f, Pairing: f}).fleetFor(owner)
}

func set(models ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range models {
		m[n] = true
	}
	return m
}

func slotsFor(f fleet, model string) (available, total, ctx int) {
	for _, s := range f.slots() {
		if s.Model == model {
			return s.AvailableSlots, s.TotalSlots, s.ContextSize
		}
	}
	return 0, 0, 0
}

func TestFleetSlots(t *testing.T) {
	f := tableFleet{clients: []types.ClientSummary{
		// alice's: 4 slots, 2 kept back for her on llama3.
		{ID: "ca", Owner: "alice", MaxConcurrent: 4, Models: set("llama3"),
			OwnerSlots: map[string]int{"llama3": 2}, ModelContextSizes: map[string]int{"llama3": 8192}},
		{ID: "cb", Owner: "bob", MaxConcurrent: 2, Models: set("llama3", "qwen"),
			ModelContextSizes: map[string]int{"llama3": 4096}},
		// dave's only slot is kept for him.
		{ID: "cd", Owner: "dave", MaxConcurrent: 1, Models: set("secret"), OwnerSlots: map[string]int{"secret": 1}},
	}, jobs: map[string][]types.JobRef{}, pairs: map[string]types.Pairing{}}

	check := func(owner, model string, wantAvail, wantTotal int) {
		t.Helper()
		if a, n, _ := slotsFor(f.view(owner), model); a != wantAvail || n != wantTotal {
			t.Errorf("%s on %s: %d of %d, want %d of %d", owner, model, a, n, wantAvail, wantTotal)
		}
	}
	check("alice", "llama3", 6, 6)
	check("alice", "qwen", 2, 2)
	check("carol", "llama3", 4, 4)
	check("dave", "secret", 1, 1)
	if got := f.view("alice").models(); !slices.Equal(got, []string{"llama3", "qwen"}) {
		t.Errorf("alice sees %v, want nothing reserved wholly for dave", got)
	}
	if _, _, ctx := slotsFor(f.view("alice"), "llama3"); ctx != 8192 {
		t.Errorf("context %d, want the largest, 8192", ctx)
	}

	// Carol's job on alice's client uses one of the slots open to others.
	f.clients[0].InFlight = 1
	f.jobs["ca"] = []types.JobRef{{Owner: "carol", Model: "llama3"}}
	check("alice", "llama3", 5, 6)
	check("carol", "llama3", 3, 4)

	// Sharing terms: a cap per requester, and idle-only while alice works.
	f.pairs["carol@ca"] = types.Pairing{Allowed: true, PerRequesterMax: 1}
	check("carol", "llama3", 2, 3)
	f.pairs["carol@ca"] = types.Pairing{Allowed: true, IdleOnly: true}
	f.jobs["ca"] = []types.JobRef{{Owner: "alice", Model: "llama3"}}
	check("carol", "llama3", 2, 6)

	// A client closed to carol does not exist for her.
	f.pairs["carol@cb"] = types.Pairing{}
	if got := f.view("carol").models(); !slices.Equal(got, []string{"llama3"}) {
		t.Errorf("carol sees %v, want only what alice's client serves", got)
	}
	f.clients[0].Draining = true
	if a, _, _ := slotsFor(f.view("alice"), "llama3"); a != 2 {
		t.Errorf("a draining client still offers slots: %d", a)
	}
}

func TestFleetCapabilities(t *testing.T) {
	f := tableFleet{clients: []types.ClientSummary{
		{ID: "c1", MaxConcurrent: 1, Models: set("text", "big"),
			ModelModalities:   map[string][]string{"text": {"text"}},
			ModelContextSizes: map[string]int{"text": 4096, "big": 32768},
			ModelNative:       map[string][]string{"big": {"anthropic"}}},
		{ID: "c2", MaxConcurrent: 1, Models: set("mystery")},
	}}.view("alice")

	if f.takesInput([]string{"text"}, []string{"vision"}) {
		t.Error("a model known to take text only was offered an image")
	}
	if !f.takesInput([]string{"mystery"}, []string{"vision"}) {
		t.Error("a model with unknown capabilities was ruled out")
	}
	if !f.takesNative([]string{"text", "big"}, "anthropic") || f.takesNative([]string{"text"}, "anthropic") {
		t.Error("native support misreported")
	}
	if n, unknown := f.contextLimit([]string{"text", "big"}); n != 32768 || unknown {
		t.Errorf("context = %d, %v", n, unknown)
	}
	if n, unknown := f.contextLimit([]string{"text", "mystery"}); n != 4096 || !unknown {
		t.Errorf("context = %d, %v; want one client's to be unknown", n, unknown)
	}
	if got := f.candidates("any", nil); !slices.Equal(got, []string{"big", "mystery", "text"}) {
		t.Errorf("any = %v", got)
	}
}

func TestFleetSlots_ModelLimit(t *testing.T) {
	f := tableFleet{clients: []types.ClientSummary{{ID: "c", Owner: "alice", MaxConcurrent: 5, InFlight: 1,
		Models: set("small", "big"), ModelSlots: map[string]int{"small": 1}, OwnerSlots: map[string]int{"small": 1}}},
		jobs:  map[string][]types.JobRef{"c": {{Owner: "alice", Model: "small"}}},
		pairs: map[string]types.Pairing{}}
	if a, n, _ := slotsFor(f.view("alice"), "small"); a != 0 || n != 1 {
		t.Errorf("small: %d of %d, want 0 of 1", a, n)
	}
	if a, n, _ := slotsFor(f.view("alice"), "big"); a != 4 || n != 5 {
		t.Errorf("big: %d of %d, want 4 of 5", a, n)
	}
	// The one slot is the owner's, so nobody else can count on the model.
	if got := f.view("bob").models(); !slices.Equal(got, []string{"big"}) {
		t.Errorf("bob sees %v, want only big", got)
	}
}
