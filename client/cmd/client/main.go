package main

import (
	"context"
	"expvar"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	clientPkg "llmesh/client"
	"llmesh/client/internal/localapi"
	"llmesh/client/internal/stats"
	"llmesh/client/internal/ws"
)

// version is set at build time via -ldflags "-X main.version=<tag>".
var version = "dev"

var log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

func main() {
	configPath := flag.String("config", "/config.yaml", "path to config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: llmesh-client [options]\n\nOptions:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, `
Config file fields (YAML):
  router_url      wss:// URL of the llmesh router  (required)
  router_token    client token from the admin UI   (required)
  max_concurrent  parallel jobs limit              (default: auto from llama.cpp total_slots, min 1)
  shutdown_drain  on SIGTERM, how long to let jobs in flight finish before
                  handing the rest back to the router (default: 60s; 0 = at once).
                  A second signal stops without waiting.
  local_api_addr  bind address for local OpenAI-compatible endpoint (default: disabled)
                  e.g. ":8089" — accepts /v1/chat/completions and /v1/models directly,
                  routing to the appropriate llama.cpp backend without going through the router.
                  Active local requests are counted as jobs in the status line.
  models:
    - endpoint:   llama.cpp base URL (e.g. http://localhost:8080)  (required)
      name:       model identifier (e.g. llama3.2:3b)
                  optional — auto-detected from the endpoint's /v1/models if omitted
`)
	}
	flag.Parse()

	if *showVersion {
		fmt.Printf("llmesh-client %s\n", version)
		os.Exit(0)
	}

	cfg, err := clientPkg.LoadConfig(*configPath)
	if err != nil {
		log.Error("config", "error", err)
		os.Exit(1)
	}
	if cfg.RouterURL == "" {
		log.Error("config: router_url must not be empty")
		os.Exit(1)
	}
	if cfg.RouterToken == "" {
		log.Error("config: router_token must not be empty")
		os.Exit(1)
	}

	log.Info("llmesh-client starting", "router", cfg.RouterURL, "models", len(cfg.Models), "max_concurrent", cfg.MaxConcurrent)

	st := stats.New()
	stats.Register(st)

	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("/debug/vars", expvar.Handler())
		srv := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			log.Info("metrics listening", "addr", cfg.MetricsAddr)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error("metrics server error", "error", err)
			}
		}()
	}

	// The first signal starts a graceful shutdown, which lets jobs in flight
	// finish for up to shutdown_drain; a second one stops without waiting.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	force := make(chan struct{})
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-sigs
		cancel()
		<-sigs
		close(force)
	}()

	conn := ws.New(cfg, version, st)
	conn.SetDrain(cfg.ShutdownDrainTimeout(), force)

	if isTerminal(os.Stderr) {
		// The pool's capacity, not cfg.MaxConcurrent, which is 0 when the
		// slot count is detected from llama.cpp.
		go runStatusLine(ctx, st, conn.SlotPool().Capacity)
	}

	localDone := make(chan struct{})
	if cfg.LocalAPIAddr == "" {
		close(localDone)
	} else {
		if !addrIsLoopback(cfg.LocalAPIAddr) && cfg.LocalAPIToken == "" {
			log.Warn("local API is bound to a non-loopback address without local_api_token — "+
				"anyone who can reach this address gets unauthenticated inference with priority over router jobs",
				"addr", cfg.LocalAPIAddr)
		}
		// Initialise the shared pool eagerly so local requests work before (and
		// during) a router outage. The capacity is refined from llama.cpp's slot
		// count at the first probe, which does not wait for the router either.
		provisional := cfg.MaxConcurrent
		if provisional < 1 {
			provisional = 1
		}
		conn.SlotPool().Init(provisional)

		localSrv := localapi.New(cfg, st, conn.SlotPool())
		localSrv.SetDrain(cfg.ShutdownDrainTimeout(), force)
		go func() {
			defer close(localDone)
			if err := localSrv.Run(ctx, cfg.LocalAPIAddr); err != nil {
				log.Error("local API error", "error", err)
			}
		}()
	}

	conn.Run(ctx) // blocks until ctx cancelled, reconnects on disconnect
	<-localDone   // local requests get the same time to finish as router jobs
	log.Info("llmesh-client: shut down")
}

// addrIsLoopback reports whether a listen address binds only the loopback
// interface. An empty host (":8089") or a wildcard host binds all interfaces
// and is therefore not loopback-only.
func addrIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isTerminal reports whether f is an interactive terminal.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// runStatusLine writes a live one-line status to stderr every second until ctx is done.
func runStatusLine(ctx context.Context, st *stats.Stats, capacity func() int) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			fmt.Fprint(os.Stderr, statusLine(st, capacity()))
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr) // leave terminal on a clean line
			return
		}
	}
}

func statusLine(st *stats.Stats, maxConcurrent int) string {
	connSym := "○"
	if st.Connected() {
		connSym = "●"
	}
	return fmt.Sprintf("\033[2K\r[llmesh-client] %s | jobs %d/%d | done %d | err %d | tok %d | up %s",
		connSym,
		st.ActiveJobs.Load(), maxConcurrent,
		st.TotalDone.Load(),
		st.TotalErrors.Load(),
		st.TotalTokens.Load(),
		formatUptime(time.Since(st.StartTime)),
	)
}

// formatUptime returns a compact human-readable duration, dropping lower-order
// units once a higher-order unit is reached:
//
//	< 1 min  → "42s"
//	< 1 hour → "5m"   (seconds dropped)
//	< 1 day  → "2h"   (minutes dropped)
//	≥ 1 day  → "3d"   (hours dropped)
func formatUptime(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
