package scheduler

import (
	"fmt"
	"log/slog"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/queue"
)

type oneClient struct {
	countingDispatcher
	client types.ClientSummary
	models []string
}

func (d *oneClient) AvailableClientList() []types.ClientSummary {
	return []types.ClientSummary{d.client}
}

func (d *oneClient) TrackJob(_ string, req types.InferenceRequest) bool {
	d.models = append(d.models, req.Model)
	return true
}

// A request the client cannot take must not keep it from the ones it can. The
// oldest request used to be selected first and ruled out afterwards, which left
// the client idle with work it could do waiting behind.
func TestDrainQueue_UnplaceableRequestDoesNotBlockTheClient(t *testing.T) {
	base := types.ClientSummary{ID: "c", Owner: "alice", MaxConcurrent: 2,
		Models:            map[string]bool{"m": true, "n": true},
		ModelContextSizes: map[string]int{"m": 8192},
		ModelModalities:   map[string][]string{"m": {types.ModalityText}},
	}
	head := types.InferenceRequest{ID: "head", Model: "m", Owner: "bob", EnqueuedAt: time.Now().Add(-time.Minute)}
	cases := map[string]func(*types.ClientSummary, *types.InferenceRequest){
		"context too small": func(_ *types.ClientSummary, r *types.InferenceRequest) { r.ContextTokens = 50000 },
		"missing modality":  func(_ *types.ClientSummary, r *types.InferenceRequest) { r.Modalities = []string{types.ModalityVision} },
		"native only": func(_ *types.ClientSummary, r *types.InferenceRequest) {
			r.Native = &types.NativeRequest{Format: types.NativeFormatAnthropic, Required: true}
		},
		"reserved slots": func(c *types.ClientSummary, _ *types.InferenceRequest) { c.OwnerSlots = map[string]int{"m": 2} },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			c, h := base, head
			setup(&c, &h)
			d := &oneClient{client: c}
			q := queue.New()
			q.Push(h)
			for i := range 2 {
				q.Push(types.InferenceRequest{ID: fmt.Sprint(i), Model: "n", Owner: "bob", EnqueuedAt: time.Now()})
			}
			New(q, d, noAlias{}, slog.Default()).drainQueue()
			if got := d.sent.Load(); got != 2 {
				t.Errorf("dispatched %d of the 2 requests the client can serve", got)
			}
			if q.Len() != 1 {
				t.Errorf("queue holds %d, want only the unplaceable request", q.Len())
			}
		})
	}
}

// An alias target that cannot take the request does not hide a lower tier on
// the same client that can.
func TestPlaceOn_FallsToATargetThatFits(t *testing.T) {
	c := types.ClientSummary{Models: map[string]bool{"small": true, "large": true},
		ModelContextSizes: map[string]int{"small": 4096, "large": 131072}}
	aliases := map[string][]types.AliasTarget{"chat": {{Model: "small", Priority: 0}, {Model: "large", Priority: 1}}}
	m, tier, ok := placeOn(&types.InferenceRequest{Model: "chat", ContextTokens: 20000}, c, aliases, func(string) bool { return true })
	if !ok || m != "large" || tier != 1 {
		t.Errorf("placed on (%q, %d, %v), want (large, 1, true)", m, tier, ok)
	}
}

// A model's own limit holds within a client with room to spare, whoever asks,
// and the client's other models use the rest.
func TestDrainQueue_ModelSlotLimit(t *testing.T) {
	d := &oneClient{client: types.ClientSummary{ID: "c", Owner: "alice", MaxConcurrent: 5,
		Models: map[string]bool{"small": true, "big": true}, ModelSlots: map[string]int{"small": 1}}}
	q := queue.New()
	for i := range 4 {
		q.Push(types.InferenceRequest{ID: fmt.Sprint("s", i), Model: "small", Owner: "alice", EnqueuedAt: time.Now()})
		q.Push(types.InferenceRequest{ID: fmt.Sprint("b", i), Model: "big", Owner: "bob", EnqueuedAt: time.Now()})
	}
	New(q, d, noAlias{}, slog.Default()).drainQueue()
	got := map[string]int{}
	for _, m := range d.models {
		got[m]++
	}
	if got["small"] != 1 || got["big"] != 4 {
		t.Errorf("dispatched %v, want 1 small and 4 big", got)
	}
}
