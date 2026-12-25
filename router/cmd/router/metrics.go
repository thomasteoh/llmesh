package main

import (
	"fmt"
	"net/http"
	"strings"

	"llmesh/router/internal/api"
	"llmesh/router/internal/hub"
	"llmesh/router/internal/latency"
	"llmesh/router/internal/queue"
	"llmesh/router/internal/stats"
)

// metricsHandler returns a Prometheus text-format handler at /metrics.
// It exposes router-level counters and gauges with no authentication so that
// Prometheus scrapers can reach it without credentials. Mount it on the main
// mux so no additional port needs to be exposed in the container.
func metricsHandler(ah *api.Handler, q *queue.Queue, h *hub.Hub, s *stats.Stats, lat *latency.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")

		var b strings.Builder

		// --- Scalar gauges/counters ---
		writeGauge(&b, "llmrouter_requests_total",
			"Total inference requests served since process start",
			float64(ah.Count()))

		writeGauge(&b, "llmrouter_queue_depth",
			"Number of requests currently waiting in the queue",
			float64(q.Len()))

		writeGauge(&b, "llmrouter_clients_connected",
			"Number of llmesh-client instances currently connected",
			float64(h.ActiveClientCount()))

		writeGauge(&b, "llmrouter_slots_total",
			"Total concurrent inference slots across all connected clients",
			float64(h.TotalSlots()))

		writeGauge(&b, "llmrouter_jobs_inflight",
			"Number of inference jobs currently dispatched to clients",
			float64(len(h.AllInFlightJobs())))

		writeGauge(&b, "llmrouter_requests_rejected_too_large_total",
			"Total requests rejected for exceeding the body-size limit since process start",
			float64(ah.RejectedTooLarge()))
		if ah.Cache != nil {
			hits, misses, _, bytes := ah.Cache.Stats()
			writeGauge(&b, "llmrouter_response_cache_hits_total",
				"Requests answered from the response cache since process start", float64(hits))
			writeGauge(&b, "llmrouter_response_cache_misses_total",
				"Requests looked up in the response cache and not found since process start", float64(misses))
			writeGauge(&b, "llmrouter_response_cache_bytes",
				"Approximate size of the answers held", float64(bytes))
		}

		writeGauge(&b, "llmrouter_multimodal_requests_total",
			"Total accepted requests carrying non-text input (images/audio) since process start",
			float64(ah.MultimodalRequests()))

		// --- Per-model counters ---
		fmt.Fprintf(&b, "# HELP llmrouter_model_requests_total Total requests per model since process start.\n")
		fmt.Fprintf(&b, "# TYPE llmrouter_model_requests_total counter\n")
		fmt.Fprintf(&b, "# HELP llmrouter_model_prompt_tokens_total Total prompt tokens per model since process start.\n")
		fmt.Fprintf(&b, "# TYPE llmrouter_model_prompt_tokens_total counter\n")
		fmt.Fprintf(&b, "# HELP llmrouter_model_completion_tokens_total Total completion tokens per model since process start.\n")
		fmt.Fprintf(&b, "# TYPE llmrouter_model_completion_tokens_total counter\n")
		for _, row := range s.ByModel() {
			fmt.Fprintf(&b, "llmrouter_model_requests_total{model=%q} %d\n", row.Name, row.Requests)
			fmt.Fprintf(&b, "llmrouter_model_prompt_tokens_total{model=%q} %d\n", row.Name, row.PromptTokens)
			fmt.Fprintf(&b, "llmrouter_model_completion_tokens_total{model=%q} %d\n", row.Name, row.CompletionTokens)
		}

		// Nothing here names a user: the endpoint needs no credentials. Usage
		// per user is on the portal's dashboard.

		// --- Latency histograms (p50/p95/p99 over rolling 10-minute window) ---
		if lat != nil {
			lat.WritePrometheus(&b)
		}

		fmt.Fprint(w, b.String())
	}
}

func writeGauge(b *strings.Builder, name, help string, val float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", name, help, name, name, val)
}
