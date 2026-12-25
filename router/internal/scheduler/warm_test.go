package scheduler

import (
	"fmt"
	"log/slog"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/queue"
)

// mesh is a hub of clients that count their jobs.
type mesh struct {
	countingDispatcher
	clients []*types.ClientSummary
	ran     map[string]string // request → client
	warm    map[string]int
}

func (d *mesh) Clients() (out []types.ClientSummary) {
	for _, c := range d.clients {
		out = append(out, *c)
	}
	return out
}

func (d *mesh) AvailableClientList() (out []types.ClientSummary) {
	for _, c := range d.Clients() {
		if c.InFlight < c.MaxConcurrent {
			out = append(out, c)
		}
	}
	return out
}

func (d *mesh) TrackJob(id string, r types.InferenceRequest) bool {
	d.ran[r.ID], d.warm[r.ID] = id, r.WarmBlocks
	d.client(id).InFlight++
	return true
}

func (d *mesh) client(id string) *types.ClientSummary {
	for _, c := range d.clients {
		if c.ID == id {
			return c
		}
	}
	return nil
}

type fixedOpts types.RequestOptimization

func (o fixedOpts) RequestOpts() types.RequestOptimization { return types.RequestOptimization(o) }

type rig struct {
	*mesh
	q *queue.Queue
	s *Scheduler
}

func newRig(slots ...int) *rig {
	d := &mesh{ran: map[string]string{}, warm: map[string]int{}}
	for i, n := range slots {
		d.clients = append(d.clients, &types.ClientSummary{ID: string(rune('A' + i)), MaxConcurrent: n, Models: map[string]bool{"m": true}})
	}
	q := queue.New()
	s := New(q, d, noAlias{}, slog.Default())
	s.SetOptProvider(fixedOpts(types.DefaultRequestOptimization()))
	return &rig{d, q, s}
}

// chain is n blocks of a conversation that opens with shared common ones.
func chain(conv, common, n int) []uint64 {
	out := make([]uint64, n)
	for i := range out {
		out[i] = uint64(i + 1)
		if i >= common {
			out[i] += uint64(conv) << 32
		}
	}
	return out
}

func (r *rig) push(id string, c []uint64, age time.Duration) {
	r.q.Push(types.InferenceRequest{ID: id, Model: "m", Owner: "bob", Priority: types.PriorityNormal, PrefixChain: c, EnqueuedAt: time.Now().Add(-age)})
	r.s.drainQueue()
}

// proven makes a client one whose backend has reported reusing prompts, and
// gives every client a speed, in tokens per second.
func (r *rig) proven(id string, rate int) {
	for range 4 {
		r.s.Observe(id, types.InferenceRequest{Model: "m", WarmBlocks: 10}, 0, 0, 10*tokensPerBlock)
	}
	for _, c := range r.clients {
		r.s.Observe(c.ID, types.InferenceRequest{Model: "m"}, rate, 1000, 0)
	}
}

func TestWarm_LongestMatchWins(t *testing.T) {
	r := newRig(1, 4) // B has more room, so it is the choice for anything cold
	r.s.warm.record(servedKey{"A", "m"}, chain(1, 10, 60), time.Now())
	r.s.warm.record(servedKey{"B", "m"}, chain(2, 10, 60), time.Now())
	r.push("next-turn", chain(1, 10, 80), 0)
	if r.ran["next-turn"] != "A" || r.warm["next-turn"] != 60 {
		t.Errorf("ran on %s with %d warm blocks, want A with 60", r.ran["next-turn"], r.warm["next-turn"])
	}
}

// A new conversation reuses a system prompt seen before, but many do not all
// pile onto the client that saw it first.
func TestWarm_SharedStart(t *testing.T) {
	r := newRig(4, 4)
	r.push("first", chain(1, 12, 20), 0)
	home := r.ran["first"]
	r.client(home).InFlight = 0
	r.push("second", chain(2, 12, 20), 0)
	if r.ran["second"] != home {
		t.Errorf("the second conversation did not go where its system prompt is")
	}
	for i := 3; i < 7; i++ {
		r.push(fmt.Sprint(i), chain(i, 12, 20), 0)
	}
	if a, b := r.client("A").InFlight, r.client("B").InFlight; a == 0 || b == 0 {
		t.Errorf("all jobs on one client: A %d, B %d", a, b)
	}
}

func TestWarm_HeadStartIsBounded(t *testing.T) {
	for age, want := range map[time.Duration]string{10 * time.Second: "warm", 2 * time.Minute: "cold"} {
		r := newRig(1)
		r.s.warm.record(servedKey{"A", "m"}, chain(1, 0, 60), time.Now())
		r.client("A").InFlight = 1
		r.push("cold", chain(2, 0, 60), age)
		r.push("warm", chain(1, 0, 60), 0)
		r.client("A").InFlight = 0
		r.s.drainQueue()
		if len(r.ran) != 1 || r.ran[want] == "" {
			t.Errorf("a cold request %v older: ran %v, want %s", age, r.ran, want)
		}
	}
}

// With every conversation opening with the same system prompt, a client still
// takes the one it has been serving before one that belongs elsewhere.
func TestWarm_SharedStartGivesNoEdge(t *testing.T) {
	r := newRig(1)
	r.s.warm.record(servedKey{"A", "m"}, chain(1, 10, 60), time.Now())
	r.client("A").InFlight = 1
	r.push("elsewhere", chain(2, 10, 60), 5*time.Second)
	r.push("here", chain(1, 10, 60), 0)
	r.client("A").InFlight = 0
	r.s.drainQueue()
	if r.ran["here"] != "A" {
		t.Errorf("ran %v, want the client's own conversation first", r.ran)
	}
}

func TestWarm_PriorityStillLeads(t *testing.T) {
	r := newRig(1)
	r.s.warm.record(servedKey{"A", "m"}, chain(1, 0, 60), time.Now())
	r.client("A").InFlight = 1
	r.push("warm", chain(1, 0, 60), 0)
	r.q.Push(types.InferenceRequest{ID: "high", Model: "m", Owner: "bob", Priority: types.PriorityHigh, EnqueuedAt: time.Now()})
	r.client("A").InFlight = 0
	r.s.drainQueue()
	if r.ran["high"] != "A" {
		t.Errorf("ran %v, want the high-priority request first", r.ran)
	}
}

func TestWarm_Hold(t *testing.T) {
	// 100 blocks is 25,600 tokens: at 2,560 a second, ten seconds' work.
	base := func() *rig {
		r := newRig(1, 1)
		r.s.warm.record(servedKey{"A", "m"}, chain(1, 0, 100), time.Now())
		r.client("A").InFlight = 1
		return r
	}
	cases := map[string]struct {
		setup func(*rig)
		age   time.Duration
		held  bool
	}{
		"proven and worth it":      {func(r *rig) { r.proven("A", 2560) }, 0, true},
		"waited long enough":       {func(r *rig) { r.proven("A", 2560) }, 11 * time.Second, false},
		"never beyond the maximum": {func(r *rig) { r.proven("A", 256) }, 21 * time.Second, false},
		"backend reports no reuse": {func(r *rig) {
			r.s.Observe("B", types.InferenceRequest{Model: "m"}, 2560, 1000, 0)
			for range 4 {
				r.s.Observe("A", types.InferenceRequest{Model: "m", WarmBlocks: 50}, 2560, 1000, 0)
			}
		}, 0, false},
		"speed unknown": {func(r *rig) {
			r.proven("A", 2560)
			delete(r.s.served.m, servedKey{"B", "m"})
		}, 0, false},
		"busy client shutting down": {func(r *rig) { r.proven("A", 2560); r.client("A").Draining = true }, 0, false},
		"option off": {func(r *rig) {
			r.proven("A", 2560)
			r.s.SetOptProvider(fixedOpts{PrefixAffinity: true})
		}, 0, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := base()
			c.setup(r)
			r.push("x", chain(1, 0, 110), c.age)
			if held := r.ran["x"] == ""; held != c.held {
				t.Errorf("held = %v, want %v (ran on %q)", held, c.held, r.ran["x"])
			}
		})
	}

	t.Run("does not block others", func(t *testing.T) {
		r := base()
		r.proven("A", 2560)
		r.push("x", chain(1, 0, 110), 0)
		r.push("cold", chain(2, 0, 5), 0)
		if r.ran["cold"] != "B" {
			t.Errorf("ran %v, want the cold request on the free client", r.ran)
		}
		r.client("A").InFlight = 0
		r.s.drainQueue()
		if r.ran["x"] != "A" {
			t.Errorf("ran %v, want the held request on its own client", r.ran)
		}
	})
}

// A held request goes elsewhere when its time is up, with nothing else
// happening to wake the scheduler.
func TestWarm_HoldEndsOnItsOwn(t *testing.T) {
	r := newRig(1, 1)
	r.s.warm.record(servedKey{"A", "m"}, chain(1, 0, 100), time.Now())
	r.client("A").InFlight = 1
	r.proven("A", 256000) // a tenth of a second's work
	r.push("x", chain(1, 0, 110), 0)
	if r.ran["x"] != "" {
		t.Fatal("not held")
	}
	select {
	case <-r.s.signal:
	case <-time.After(3 * time.Second):
		t.Fatal("no wake-up")
	}
	r.s.drainQueue()
	if r.ran["x"] != "B" {
		t.Errorf("ran on %q, want B", r.ran["x"])
	}
}

func TestWarmIndex_Ages(t *testing.T) {
	x, k, now := warmIndex{}, servedKey{"A", "m"}, time.Now()
	x.record(k, chain(1, 0, 10), now)
	x.expire(now.Add(warmTTL + time.Second))
	if n := x.matched(k, chain(1, 0, 10)); n != 10 {
		t.Errorf("forgotten after one period: %d", n)
	}
	x.expire(now.Add(2*warmTTL + 2*time.Second))
	if len(x) != 0 {
		t.Error("kept past two periods")
	}
	for i := range 100 {
		x.record(k, chain(i, 0, 1000), now)
	}
	if n := len(x[k].cur) + len(x[k].old); n > 2*warmMaxBlocks {
		t.Errorf("holds %d blocks", n)
	}
	if n := x.matched(k, chain(99, 0, 1000)); n != 1000 {
		t.Errorf("the latest prompt matches %d blocks", n)
	}
}

func TestWarm_Tuning(t *testing.T) {
	tuned := func(change func(*types.RequestOptimization), slots ...int) *rig {
		r := newRig(slots...)
		o := types.DefaultRequestOptimization()
		change(&o)
		r.s.SetOptProvider(fixedOpts(o))
		r.s.warm.record(servedKey{"A", "m"}, chain(1, 0, 40), time.Now())
		return r
	}
	// 40 blocks are 10,240 tokens, so a running job at 2,000 does not send the
	// conversation away and one at 20,000 does.
	for cost, want := range map[int]string{2000: "A", 20000: "B"} {
		r := tuned(func(o *types.RequestOptimization) { o.JobCostTokens = cost }, 4, 4)
		r.client("A").InFlight = 1
		r.push("x", chain(1, 0, 40), 0)
		if r.ran["x"] != want {
			t.Errorf("job cost %d: ran on %s, want %s", cost, r.ran["x"], want)
		}
	}
	for secs, want := range map[int]string{0: "cold", 30: "warm"} {
		r := tuned(func(o *types.RequestOptimization) { o.WarmHeadStartSeconds = secs }, 1)
		r.client("A").InFlight = 1
		r.push("cold", chain(2, 0, 40), 10*time.Second)
		r.push("warm", chain(1, 0, 40), 0)
		r.client("A").InFlight = 0
		r.s.drainQueue()
		if r.ran[want] == "" {
			t.Errorf("head start %ds: ran %v, want %s", secs, r.ran, want)
		}
	}
	// Evaluating 10,240 tokens at 256 a second takes 40 seconds.
	for secs, held := range map[int]bool{5: false, 60: true} {
		r := tuned(func(o *types.RequestOptimization) { o.MaxWaitSeconds = secs }, 1, 1)
		r.proven("A", 256)
		r.client("A").InFlight = 1
		r.push("x", chain(1, 0, 40), 10*time.Second)
		if (r.ran["x"] == "") != held {
			t.Errorf("longest wait %ds: ran on %q after 10s", secs, r.ran["x"])
		}
	}
}
