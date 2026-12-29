package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"llmesh/pkg/types"
)

// The answer channel can close at the moment a silent worker is given up on.
// Emptying it before the retry must then come to an end.
func TestBatchResponse_ChannelClosedAsTheWorkerGoesSilent(t *testing.T) {
	SetLogger(slog.New(slog.DiscardHandler))
	for range 40 { // which of the two is seen first is up to chance
		synctest.Test(t, func(t *testing.T) {
			h, _, _, _ := pumpHandler(time.Second)
			ch := make(chan *types.ChunkMsg, 1)
			ch <- &types.ChunkMsg{}
			time.AfterFunc(time.Second, func() { close(ch) })
			done := make(chan struct{})
			go func() {
				defer close(done)
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				h.batchResponse(httptest.NewRecorder(), r, &types.InferenceRequest{ID: "r"}, ch, nil, nil)
			}()
			<-done
		})
	}
}
