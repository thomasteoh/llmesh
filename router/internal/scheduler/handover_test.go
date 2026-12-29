package scheduler

import (
	"log/slog"
	"testing"

	"llmesh/pkg/types"
	"llmesh/router/internal/queue"
)

// refusing is a mesh in which some clients cannot be handed a job.
type refusing struct {
	*mesh
	full, gone map[string]bool
	onTrack    func(requestID string)
	canceled   []string
}

func (d *refusing) TrackJob(id string, r types.InferenceRequest) bool {
	if d.gone[id] {
		return false
	}
	d.mesh.TrackJob(id, r)
	if d.onTrack != nil {
		d.onTrack(r.ID)
	}
	return true
}

func (d *refusing) UntrackJob(id, req string) bool {
	delete(d.ran, req)
	return true
}

func (d *refusing) SendToClient(id string, msg any) bool {
	if c, ok := msg.(types.CancelMsg); ok {
		d.canceled = append(d.canceled, c.RequestID)
	}
	return !d.full[id]
}

func (d *refusing) JobRefsOn(string) []types.JobRef { return nil }

type fastAlias struct{}

func (fastAlias) AliasMap() map[string][]string { return map[string][]string{"fast": {"m", "n"}} }
func (fastAlias) AliasTargets() map[string][]types.AliasTarget {
	return map[string][]types.AliasTarget{"fast": {{Model: "m", Priority: 0}, {Model: "n", Priority: 1}}}
}

func newRefusing() (*refusing, *queue.Queue, *Scheduler) {
	r := newRig(1, 1)
	r.clients[1].Models = map[string]bool{"n": true}
	d := &refusing{mesh: r.mesh, full: map[string]bool{}, gone: map[string]bool{}}
	return d, r.q, New(r.q, d, fastAlias{}, slog.New(slog.DiscardHandler))
}

// A client that will not take a job must not keep the drain from the others,
// nor tie the request to the model it would have run.
func TestDrain_GoesOnPastAClientThatRefuses(t *testing.T) {
	for _, how := range []string{"full", "gone"} {
		t.Run(how, func(t *testing.T) {
			d, q, s := newRefusing()
			if how == "full" {
				d.full["A"] = true
			} else {
				d.gone["A"] = true
			}
			q.Push(types.InferenceRequest{ID: "r", Model: "fast"})
			s.drainQueue()
			if d.ran["r"] != "B" {
				t.Fatalf("ran on %q, want the fallback on B; queued: %+v", d.ran["r"], q.Snapshot())
			}
		})
	}
}

func TestDrain_PutsBackTheRequestAsItCame(t *testing.T) {
	d, q, s := newRefusing()
	d.full["A"], d.full["B"] = true, true
	q.Push(types.InferenceRequest{ID: "r", Model: "fast"})
	s.drainQueue()
	got := q.Snapshot()
	if len(got) != 1 || got[0].Model != "fast" {
		t.Fatalf("queue = %+v, want the request under its alias", got)
	}
}

// A caller that leaves while its request is between the queue and a client
// must not have it run regardless.
func TestDrain_DropsARequestWhoseCallerLeftOnTheWay(t *testing.T) {
	d, q, s := newRefusing()
	wanted := true
	s.SetWanted(func(string) bool { return wanted })
	d.onTrack = func(string) { wanted = false }
	q.Push(types.InferenceRequest{ID: "r", Model: "fast"})
	s.drainQueue()
	if len(d.ran) != 0 || q.Len() != 0 {
		t.Fatalf("still running %v or queued %d", d.ran, q.Len())
	}
}

func TestDrain_RepeatsACancelThatOvertookTheJob(t *testing.T) {
	d, q, s := newRefusing()
	asked := 0
	s.SetWanted(func(string) bool { asked++; return asked == 1 }) // leaves just before the send
	q.Push(types.InferenceRequest{ID: "r", Model: "fast"})
	s.drainQueue()
	if len(d.canceled) != 1 || d.canceled[0] != "r" {
		t.Fatalf("cancels sent: %v, want r", d.canceled)
	}
}

// holding also says which jobs it still has.
type holding struct {
	*refusing
	timedOut bool
}

func (h *holding) HoldsJob(string, string) bool { return !h.timedOut }

// An attempt that times out on its way to the client is canceled there though
// the request itself is still wanted.
func TestDrain_RepeatsATimeoutThatOvertookTheJob(t *testing.T) {
	for _, timedOut := range []bool{false, true} {
		d, q, _ := newRefusing()
		s := New(q, &holding{d, timedOut}, fastAlias{}, slog.New(slog.DiscardHandler))
		s.SetWanted(func(string) bool { return true })
		q.Push(types.InferenceRequest{ID: "r", Model: "fast"})
		s.drainQueue()
		if got := len(d.canceled) == 1; got != timedOut {
			t.Errorf("timed out %v: cancels sent: %v", timedOut, d.canceled)
		}
	}
}

func TestDrain_DropsARequestNoLongerAllowed(t *testing.T) {
	d, q, s := newRefusing()
	s.SetRefuse(func(r types.InferenceRequest) bool { return r.KeyHash == "revoked" })
	q.Push(types.InferenceRequest{ID: "no", Model: "fast", KeyHash: "revoked"})
	q.Push(types.InferenceRequest{ID: "yes", Model: "fast", KeyHash: "good"})
	s.drainQueue()
	if len(d.ran) != 1 || d.ran["yes"] == "" || q.Len() != 0 {
		t.Fatalf("ran %v, %d queued", d.ran, q.Len())
	}
}
