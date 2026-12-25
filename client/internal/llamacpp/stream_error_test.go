package llamacpp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

// llama.cpp reports a failure after the 200 as an event and then ends the
// stream, which was reported as "ended before completion".
func TestStreamErrorEventCarriesReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"+
			"data: {\"error\":{\"code\":500,\"message\":\"failed to decode\",\"type\":\"server_error\"}}\n\n")
	}))
	defer srv.Close()
	err := New(srv.URL, nil).Infer(context.Background(), types.InferenceRequest{Model: "m", Stream: true}, "", func(Chunk) {})
	var e *upstream.Error
	if !errors.As(err, &e) || e.Status != 500 || e.Message != "failed to decode" {
		t.Fatalf("got %v", err)
	}
}
