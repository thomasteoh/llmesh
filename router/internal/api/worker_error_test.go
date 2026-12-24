package api

import (
	"net/http/httptest"
	"testing"

	"llmesh/pkg/types"
)

// WriteHeader panics on a status of 0, which is what a terminal chunk made
// anywhere but in WorkerErrorChunk has.
func TestWorkerErrorWithoutStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	workerError(rec, types.ChunkMsg{Done: true, Error: "stopping"})
	if want := `{"error":{"message":"stopping","type":"worker_error"}}` + "\n"; rec.Code != 502 || rec.Body.String() != want {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
}
