package main

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"llmesh/router/internal/api"
	"llmesh/router/internal/hub"
	"llmesh/router/internal/queue"
	"llmesh/router/internal/stats"
)

// /metrics needs no credentials, so it must not say who uses the router.
func TestMetricsNameNoUser(t *testing.T) {
	s := stats.New()
	s.Record("m1", "alice", 10, 5)
	rr := httptest.NewRecorder()
	metricsHandler(&api.Handler{}, queue.New(), hub.New(slog.New(slog.DiscardHandler)), s, nil)(rr, httptest.NewRequest("GET", "/metrics", nil))
	body := rr.Body.String()
	if strings.Contains(body, "alice") {
		t.Error("/metrics names a user")
	}
	if !strings.Contains(body, `llmrouter_model_requests_total{model="m1"} 1`) {
		t.Errorf("model counters missing:\n%s", body)
	}
}
