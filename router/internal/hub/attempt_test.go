package hub

import (
	"testing"
	"time"

	"llmesh/pkg/types"
)

type attemptCapture []types.Attempt

func (c *attemptCapture) RecordAttempt(a types.Attempt) { *c = append(*c, a) }

// Every way an attempt can end is recorded once, under its own outcome.
func TestAttempts_EveryEnding(t *testing.T) {
	for name, c := range map[string]struct {
		end    func(t *testing.T, h *Hub, c *Client)
		want   string
		status int
	}{
		"finished":     {func(t *testing.T, h *Hub, c *Client) { h.dispatch(c, chunkJSON("r1", "", true)) }, types.OutcomeOK, 0},
		"error":        {func(t *testing.T, h *Hub, c *Client) { h.dispatch(c, errorJSON(t, 500)) }, types.OutcomeError, 500},
		"rate limited": {func(t *testing.T, h *Hub, c *Client) { h.dispatch(c, errorJSON(t, 429)) }, types.OutcomeLimited, 429},
		"released": {func(t *testing.T, h *Hub, c *Client) {
			h.dispatch(c, mustJSON(t, map[string]any{"type": "release", "request_id": "r1", "reason": types.ReleaseShutdown}))
		}, types.OutcomeLost, 0},
		"caller left": {func(t *testing.T, h *Hub, c *Client) { h.CancelRequest("r1") }, types.OutcomeStopped, 0},
		"silent":      {func(t *testing.T, h *Hub, c *Client) { h.TimeoutRequest("r1") }, types.OutcomeTimeout, 0},
		"lease ran out": {func(t *testing.T, h *Hub, c *Client) {
			h.mu.Lock()
			if rec, ok := h.jobs["r1"]; ok {
				rec.DispatchedAt, rec.LeaseExpiry = time.Now().Add(-time.Hour), time.Now().Add(-30*time.Minute)
				h.jobs["r1"] = rec
			}
			h.mu.Unlock()
			h.handleExpiredLeases()
		}, types.OutcomeTimeout, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h, client, _ := chunkHub(t)
			var got attemptCapture
			h.Attempts = &got
			h.TrackJob(client.ID, types.InferenceRequest{ID: "r0", Model: "m"})
			h.TrackJob(client.ID, types.InferenceRequest{ID: "r1", Model: "m", RequestedModel: "chat", Owner: "bob", APIKeyLabel: "bob/k", Attempts: 1, EnqueuedAt: time.Now()})
			c.end(t, h, client)
			c.end(t, h, client) // a second message about it changes nothing
			if len(got) != 1 {
				t.Fatalf("recorded %d attempts, want 1: %+v", len(got), got)
			}
			a := got[0]
			if a.Outcome != c.want || a.Status != c.status {
				t.Errorf("got %s %d, want %s %d", a.Outcome, a.Status, c.want, c.status)
			}
			if a.RequestID != "r1" || a.Number != 2 || a.Model != "m" || a.Requested != "chat" || a.Client != "alice/mac" || a.Owner != "bob" || a.KeyLabel != "bob/k" || a.Running != 2 {
				t.Errorf("wrong details: %+v", a)
			}
		})
	}
}

// A worker that hands a job back because it is busy never began it.
func TestAttempts_BusyReleaseIsNotOne(t *testing.T) {
	h, c, _ := chunkHub(t)
	var got attemptCapture
	h.Attempts, h.OnRelease = &got, func(types.InferenceRequest) {}
	c.localBusy.Store(1)
	h.TrackJob(c.ID, types.InferenceRequest{ID: "r1", Model: "m"})
	h.dispatch(c, mustJSON(t, map[string]any{"type": "release", "request_id": "r1", "reason": types.ReleaseBusy}))
	if len(got) != 0 {
		t.Errorf("recorded %+v", got)
	}
}

func errorJSON(t *testing.T, status int) []byte {
	return mustJSON(t, map[string]any{"type": "error", "request_id": "r1", "message": "no", "status": status})
}
