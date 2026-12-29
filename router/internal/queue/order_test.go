package queue

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"llmesh/pkg/types"
)

// The queue passes over requests that can't win. That must never change which
// one does.
func TestPeekBestForClient_PicksWhatAFullComparisonWould(t *testing.T) {
	const most = 30 * time.Second
	base := time.Unix(1000, 0)
	for seed := range 2000 {
		r := rand.New(rand.NewSource(int64(seed)))
		q := New()
		starts, barred, held := map[string]time.Duration{}, map[string]bool{}, map[string]bool{}
		for i := range 1 + r.Intn(30) {
			id := fmt.Sprint(i)
			q.Push(types.InferenceRequest{ID: id, Model: []string{"a", "b"}[r.Intn(2)], Owner: []string{"me", "x", "y"}[r.Intn(3)],
				Priority: types.Priority(r.Intn(3)), EnqueuedAt: base.Add(time.Duration(r.Intn(90_000)) * time.Millisecond)})
			starts[id], barred[id] = time.Duration(r.Int63n(int64(most)+1)), r.Intn(4) == 0
			held[id] = r.Intn(4) == 0
		}
		var want *types.InferenceRequest
		for _, req := range q.Snapshot() {
			if req.Model != "a" || barred[req.ID] || held[req.ID] {
				continue
			}
			req.EnqueuedAt = req.EnqueuedAt.Add(-starts[req.ID])
			if want == nil || types.BetterRequest(req, *want, req.Owner == "me", want.Owner == "me") {
				want = &req
			}
		}
		got := q.PeekBestForClient(map[string]bool{"a": true}, nil, "me", most, func(req *types.InferenceRequest) (time.Duration, bool) {
			return starts[req.ID], !barred[req.ID]
		}, func(req *types.InferenceRequest) bool { return held[req.ID] })
		if (got == nil) != (want == nil) || got != nil && got.ID != want.ID {
			t.Fatalf("seed %d: got %+v, want %+v", seed, got, want)
		}
	}
}
