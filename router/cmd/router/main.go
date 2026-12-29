package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"llmesh/pkg/types"
	routerPkg "llmesh/router"
	"llmesh/router/internal/admin"
	"llmesh/router/internal/api"
	"llmesh/router/internal/correlation"
	"llmesh/router/internal/dedup"
	"llmesh/router/internal/health"
	"llmesh/router/internal/hub"
	"llmesh/router/internal/latency"
	"llmesh/router/internal/logring"
	"llmesh/router/internal/queue"
	"llmesh/router/internal/respcache"
	"llmesh/router/internal/scheduler"
	"llmesh/router/internal/stats"
)

// version is set at build time via -ldflags "-X main.version=<tag>".
var version = "dev"

var sink = logring.New(logring.DefaultCap)

var log = logring.NewLogger(sink, "router", slog.LevelInfo)

// rootToPortal sends the site root to the portal, which sends a visitor who
// is not signed in to sign-in (or, on first run, to setup). There is no
// landing page. 302 rather than 301, so browsers do not cache the redirect.
func rootToPortal(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/portal/", http.StatusFound)
}

func main() {
	configPath := flag.String("config", "/config.yaml", "path to config file")
	statePath := flag.String("state", "/state.json", "path to the state database (SQLite); a legacy state.json at this path is migrated automatically")
	flag.Parse()

	cfg, err := routerPkg.LoadConfig(*configPath)
	if err != nil {
		log.Error("config", "error", err)
		os.Exit(1)
	}

	timeouts := cfg.ResolvedTimeouts()
	hub.LeaseDuration = timeouts.Lease

	q := queue.New()
	q.MaxDepth = timeouts.QueueMaxDepth
	store := correlation.New(logring.NewLogger(sink, "correlation", slog.LevelInfo))
	h := hub.New(logring.NewLogger(sink, "hub", slog.LevelInfo))
	h.Latency = latency.New()
	reqStats := stats.New()
	api.SetLogger(logring.NewLogger(sink, "api", slog.LevelInfo))

	h.OnChunk = func(msg types.ChunkMsg) {
		switch store.Send(msg) {
		case correlation.SendOK:
			// delivered
		case correlation.SendNotFound:
			if !msg.Done {
				log.Debug("chunk dropped: no handler registered (request timed out or cancelled)",
					"request_id", msg.RequestID)
			}
		case correlation.SendFull:
			// Handler is not consuming fast enough — cancel the job to avoid
			// silently truncating the response stream.
			log.Warn("correlation: handler backpressure, cancelling request",
				"request_id", msg.RequestID)
			h.CancelRequest(msg.RequestID)
		}
	}
	h.OnError = func(msg types.ErrorMsg) {
		log.Error("client error for request", "request_id", msg.RequestID, "message", msg.Message, "final", msg.Final)
		if result := store.Send(api.WorkerErrorChunk(msg)); result == correlation.SendNotFound {
			log.Debug("error done-chunk dropped, handler already gone", "request_id", msg.RequestID)
		}
	}

	// adminHandler must be created before scheduler so State() is available as AliasProvider.
	// Wire reqCount after apiHandler is created using a closure that captures the pointer.
	var apiHandler *api.Handler

	adminHandler, err := admin.New(*statePath, h, q, func() int64 {
		if apiHandler == nil {
			return 0
		}
		return apiHandler.Count()
	}, reqStats, version, cfg.Name, cfg.Host, sink)
	if err != nil {
		log.Error("admin", "error", err)
		os.Exit(1)
	}
	adminHandler.SetRequestFailer(func(id, reason string) {
		store.Send(api.WorkerErrorChunk(types.ErrorMsg{RequestID: id, Message: reason, Final: true}))
	})
	adminHandler.SetProxyHops(cfg.ProxyHops())

	sched := scheduler.New(q, h, adminHandler.State(), logring.NewLogger(sink, "scheduler", slog.LevelInfo))
	sched.SetOptProvider(adminHandler.State())
	sched.SetPairingPolicy(admin.SchedulerPairing{State: adminHandler.State()})
	sched.Start()
	// Wire hub callbacks that wake the scheduler (moved here from scheduler.New since
	// scheduler now accepts a Dispatcher interface rather than *hub.Hub directly).
	h.OnAvailable = func() { sched.Wake() }
	h.CanRunElsewhere = sched.CanRun
	h.OnServed = sched.Observe
	h.TokenActive = adminHandler.State().ClientTokenActive
	h.OnRelease = func(req types.InferenceRequest) {
		store.Send(api.RequeuedChunk(req.ID))
		q.Push(req)
		sched.Wake()
	}
	h.StartLeaseReaper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Re-check identity-provider-managed accounts on the interval set in the
	// portal (off unless configured).
	go adminHandler.RunOIDCRevalidation(ctx)

	webhooksDone := make(chan struct{})
	go func() {
		defer close(webhooksDone)
		adminHandler.RunWebhooks(ctx)
	}()

	// Persistent time-series usage tracking, flushed to the state DB.
	usageRec := admin.NewUsageRecorder(adminHandler.State(), logring.NewLogger(sink, "admin", slog.LevelInfo))

	// Persistent inference-performance tracking, likewise flushed to the state DB.
	perfRec := admin.NewPerfRecorder(adminHandler.State(), logring.NewLogger(sink, "admin", slog.LevelInfo))
	h.Perf = perfBridge{perfRec}
	requestLog := admin.NewRequestLog(adminHandler.State(), cfg.RequestLogDays(admin.DefaultRequestLogDays), logring.NewLogger(sink, "admin", slog.LevelInfo))
	h.Attempts = requestLog
	adminHandler.RequestLogDays = cfg.RequestLogDays(admin.DefaultRequestLogDays)

	apiHandler = &api.Handler{
		Keys:              adminHandler.State(),
		Fleet:             h,
		Pairing:           admin.SchedulerPairing{State: adminHandler.State()},
		Aliases:           adminHandler.State(),
		Rules:             adminHandler.State(),
		Opts:              adminHandler.State(),
		Stats:             reqStats,
		Usage:             usageRec,
		Queue:             q,
		Correlation:       store,
		Scheduler:         sched,
		Canceller:         h,
		Limits:            adminHandler.State(),
		Access:            adminHandler.State(),
		Budgets:           adminHandler.State(),
		ModelAttrs:        []api.ModelAttrSource{h, adminHandler.State()},
		ProxyHops:         cfg.ProxyHops(),
		Dedup:             dedup.New(logring.NewLogger(sink, "dedup", slog.LevelInfo)),
		Cache:             respcache.New(),
		MaxRequestBytes:   cfg.MaxRequestBytes(),
		TTFTTimeout:       timeouts.TTFT,
		ActivityTimeout:   timeouts.Activity,
		BatchTimeout:      timeouts.Batch,
		KeepAliveInterval: timeouts.KeepAlive,
	}

	adminHandler.ContextSample = apiHandler.ContextSample
	go expireAnswers(ctx, apiHandler.Cache, adminHandler.State())

	mux := http.NewServeMux()
	mux.HandleFunc("/", rootToPortal)
	mux.Handle("/downloads/", http.StripPrefix("/downloads/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", "attachment")
		http.FileServer(http.Dir("/downloads")).ServeHTTP(w, r)
	})))
	mux.HandleFunc("/v1/models", apiHandler.ModelList())
	mux.HandleFunc("/v1/models/slots", apiHandler.ModelSlots())
	mux.HandleFunc("/v1/chat/completions", apiHandler.OpenAI())
	mux.HandleFunc("/v1/messages", apiHandler.Anthropic())
	mux.HandleFunc("/v1/messages/count_tokens", apiHandler.AnthropicCountTokens())
	mux.HandleFunc("/v1/responses", apiHandler.Responses())
	mux.HandleFunc("/ws/client", func(w http.ResponseWriter, r *http.Request) {
		token := api.ExtractBearer(r)
		if token == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ct, ok := adminHandler.State().LookupActiveClientToken(token)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// The hub is keyed by the token hash so plaintext secrets never sit in
		// the connection registry or in-flight job records.
		h.ServeWS(w, r, ct.Name, ct.Owner, ct.TokenHash, adminHandler.State().ReservedSlotsFor(ct.TokenHash))
	})
	mux.HandleFunc("/health", health.Handler(version, h, q.Len, reqStats))
	mux.HandleFunc("/metrics", metricsHandler(apiHandler, q, h, reqStats, h.Latency))
	mux.Handle("/portal/", adminHandler)
	mux.Handle("/portal", adminHandler)
	// Backward-compat redirect: old /admin bookmarks → /portal
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		target := "/portal" + r.URL.Path[len("/admin"):]
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
	mux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/portal", http.StatusMovedPermanently)
	})

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	log.Info("llmesh-router listening on", "version", version, "addr", addr)
	srv := &http.Server{
		Addr:    addr,
		Handler: secureHeaders(mux),
		// Bound the time to read request headers so a slowloris client cannot
		// hold a connection (and goroutine + fd) open indefinitely. WriteTimeout
		// and IdleTimeout stay 0 because SSE streams are long-lived by design.
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       0,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	// Serving stops as soon as Shutdown is called, well before the work below
	// is done, so main waits for this rather than for ListenAndServe.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-sigCh
		log.Info("shutting down...")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()

		// Stop dispatch so no new jobs are sent to workers.
		sched.Stop()

		// Drain queued (not-yet-dispatched) requests and send terminal error chunks
		// so HTTP handlers unblock immediately rather than waiting for the TTFT timeout.
		if drained := q.Drain(); len(drained) > 0 {
			log.Info("shutdown: draining queued requests", "count", len(drained))
			for _, req := range drained {
				store.Send(types.ChunkMsg{
					Type:         "chunk",
					RequestID:    req.ID,
					Done:         true,
					FinishReason: "error",
					Error:        shutdownReason,
				})
			}
		}

		// Drain in-flight requests (already dispatched to workers). This sends a
		// terminal error chunk to every waiting SSE handler so they close their
		// streams immediately rather than blocking srv.Shutdown until the 30s timeout.
		if n := store.DrainAll(shutdownReason); n > 0 {
			log.Info("shutdown: terminating active SSE streams", "count", n)
		}

		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("shutdown error", "error", err)
		}

		// Flush buffered counters after in-flight requests have settled.
		usageRec.Close()
		perfRec.Close()
		requestLog.Close()
		cancel()
		<-webhooksDone
		log.Info("shutdown complete")
	}()

	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Error("server", "error", err)
		os.Exit(1)
	}
	<-stopped
}

// shutdownReason is what callers still waiting at shutdown are told.
const shutdownReason = "the router is shutting down, try again shortly"

// expireAnswers keeps the cache to the size set, and drops answers once they are too old to be used, and all
// of them soon after the response cache is switched off.
func expireAnswers(ctx context.Context, c *respcache.Cache, state *admin.State) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			opts := state.RequestOpts()
			c.SetMaxBytes(opts.ResponseCacheMB << 20)
			if opts.ResponseCache {
				c.Expire(time.Duration(opts.ResponseCacheMinutes) * time.Minute)
			} else {
				c.Expire(0)
			}
		}
	}
}

// perfBridge lets the hub hand performance samples to the admin recorder without
// either package importing the other, following the same decoupling the api
// handler uses for its stores. The two sample types are structurally identical;
// this is the one place that has to know it.
type perfBridge struct{ rec *admin.PerfRecorder }

func (b perfBridge) RecordPerf(s hub.PerfSample) {
	b.rec.RecordPerf(admin.PerfSample{
		Owner:         s.Owner,
		KeyLabel:      s.KeyLabel,
		Model:         s.Model,
		Client:        s.Client,
		QueueMS:       s.QueueMS,
		TotalMS:       s.TotalMS,
		TTFTMS:        s.TTFTMS,
		PrefillMS:     s.PrefillMS,
		PrefillTokens: s.PrefillTokens,
		DecodeMS:      s.DecodeMS,
		DecodeTokens:  s.DecodeTokens,
		PromptTokens:  s.PromptTokens,
		CachedTokens:  s.CachedTokens,
		FromBackend:   s.FromBackend,
	})
}

func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}
