package api

import (
	"log/slog"
	"net/http"

	"llmesh/pkg/types"
	"llmesh/router/internal/correlation"
)

// Requeue returns the hub's handler for a job a client did not finish: it tells
// the caller, and queues the request for another client, unless the caller left
// while it was in neither place for a cancel to find.
func Requeue(store *correlation.Store, q Enqueuer, sched Waker) func(types.InferenceRequest) {
	return func(req types.InferenceRequest) {
		store.Send(RequeuedChunk(req.ID))
		q.Push(req)
		if !store.Has(req.ID) {
			q.PopByID(req.ID)
			return
		}
		sched.Wake()
	}
}

// RefuseWithdrawn returns the scheduler's last check on a request: it ends one
// whose API key has been withdrawn while it waited.
func RefuseWithdrawn(store *correlation.Store, withdrawn func(keyHash string) bool) func(types.InferenceRequest) bool {
	return func(req types.InferenceRequest) bool {
		if !withdrawn(req.KeyHash) {
			return false
		}
		store.Send(types.ChunkMsg{Type: "chunk", RequestID: req.ID, Done: true, FinishReason: "error",
			Error: "the API key was revoked, disabled or expired before the request could run", ErrorStatus: http.StatusUnauthorized})
		return true
	}
}

// DeliverChunk returns the hub's chunk handler: it passes each chunk to the
// caller waiting for it.
func DeliverChunk(store *correlation.Store, jobs Canceller, log *slog.Logger) func(types.ChunkMsg) {
	return func(msg types.ChunkMsg) {
		switch store.Send(msg) {
		case correlation.SendOK:
			// delivered
		case correlation.SendNotFound:
			// Nobody wants the rest, so the worker should not go on with it.
			if !msg.Done {
				log.Debug("chunk dropped: no handler registered (request timed out or cancelled)",
					"request_id", msg.RequestID)
				jobs.CancelRequest(msg.RequestID)
			}
		case correlation.SendFull:
			// Handler is not consuming fast enough — cancel the job to avoid
			// silently truncating the response stream.
			log.Warn("correlation: handler backpressure, cancelling request",
				"request_id", msg.RequestID)
			jobs.CancelRequest(msg.RequestID)
		}
	}
}
