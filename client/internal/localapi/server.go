// Package localapi exposes a local OpenAI-compatible HTTP endpoint that routes
// requests directly to the appropriate llama.cpp backend, bypassing the router.
// Each active request occupies an active-job slot in the shared stats counter
// so it is visible in the status line alongside router-dispatched jobs.
package localapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	clientPkg "llmesh/client"
	"llmesh/client/internal/stats"
	"llmesh/pkg/upstream"
	"llmesh/pkg/wsclient"
)

const maxBodyBytes = 10 << 20 // 10 MiB

var log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

// Server serves the local API endpoint.
type Server struct {
	cfg  *clientPkg.Config
	st   *stats.Stats
	pool *wsclient.SlotPool

	// drainTimeout is how long shutdown lets requests in flight finish;
	// force ends the wait early.
	drainTimeout time.Duration
	force        <-chan struct{}
}

// SetDrain makes shutdown let requests in flight finish for up to timeout, or
// until force is closed. Call before Run; without it they are cut off at once.
func (s *Server) SetDrain(timeout time.Duration, force <-chan struct{}) {
	s.drainTimeout = timeout
	s.force = force
}

// New creates a Server. pool is the shared slot pool from the wsclient connection;
// local requests acquire from it with priority over router-dispatched jobs.
// Call Run to start listening.
func New(cfg *clientPkg.Config, st *stats.Stats, pool *wsclient.SlotPool) *Server {
	return &Server{cfg: cfg, st: st, pool: pool}
}

// Run starts the HTTP server and blocks until ctx is cancelled and requests
// in flight have finished or been cut off (see SetDrain).
func (s *Server) Run(ctx context.Context, addr string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("GET /v1/models", s.handleModels)

	srv := &http.Server{
		Addr:    addr,
		Handler: mux,
		// Bounds how long a connection may take to send its headers, so a
		// caller that never finishes one cannot hold sockets open for good.
		// No write timeout: a generation can stream for many minutes.
		ReadHeaderTimeout: 10 * time.Second,
	}

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), s.drainTimeout)
		defer cancel()
		go func() {
			select {
			case <-s.force:
				cancel()
			case <-shutCtx.Done():
			}
		}()
		if srv.Shutdown(shutCtx) != nil {
			_ = srv.Close()
		}
	}()

	log.Info("local API listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("local API: %w", err)
	}
	// ListenAndServe returns as soon as shutdown starts, not when it ends.
	<-drained
	return nil
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w, r) {
		return
	}

	// Requiring JSON makes this a non-simple request under CORS, so a web page
	// cannot fire it cross-origin without a preflight the server never answers.
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}

	// MaxBytesReader (not LimitReader) so an oversized body is rejected with a
	// clear error rather than silently truncated into invalid JSON.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			fmt.Fprint(w, `{"error":"request body too large"}`)
			return
		}
		http.Error(w, `{"error":"failed to read request body"}`, http.StatusBadRequest)
		return
	}

	var envelope struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	endpoint := s.cfg.EndpointFor(envelope.Model)
	if endpoint == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"error":"model %q not available on this client"}`, envelope.Model)
		return
	}

	body, err = withChatTemplate(body, s.cfg.ChatTemplateFor(envelope.Model))
	if err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	target, err := url.Parse(upstream.JoinURL(endpoint, "/v1/chat/completions"))
	if err != nil {
		http.Error(w, `{"error":"invalid backend endpoint"}`, http.StatusInternalServerError)
		return
	}

	if !s.pool.AcquireLocal(r.Context()) {
		return // client disconnected while waiting for a slot
	}
	s.st.IncrActive()
	defer func() {
		s.pool.ReleaseLocal()
		s.st.DecrActive()
		s.st.IncrDone()
	}()

	// Backend headers (bearer api_key and/or custom headers) configured for this
	// model, injected after the caller's local-API token is stripped.
	backendHeaders := s.cfg.HeadersFor(envelope.Model)

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path, req.URL.RawPath = target.Path, target.RawPath
			req.URL.RawQuery = ""
			req.Host = target.Host
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			req.Header.Del("Authorization")
			for k, vs := range backendHeaders {
				for _, v := range vs {
					req.Header.Set(k, v)
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // client disconnected
			}
			log.Error("local API: proxy error", "error", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, `{"error":"backend unavailable: %s"}`, err.Error())
		},
	}

	proxy.ServeHTTP(w, r)
}

// withChatTemplate sets chat_template on a request body that has none, so a
// template configured for the model applies to local requests as it does to
// router jobs. A caller's own chat_template is left alone.
func withChatTemplate(body []byte, template string) ([]byte, error) {
	if template == "" {
		return body, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if _, set := fields["chat_template"]; set {
		return body, nil
	}
	t, err := json.Marshal(template)
	if err != nil {
		return nil, err
	}
	fields["chat_template"] = t
	return json.Marshal(fields)
}

// admit runs the checks every local request must pass and writes the refusal
// when one fails. Browsers are not supported callers: the endpoint sends no
// CORS headers, so a legitimate page could never read a response anyway, and
// refusing them closes off drive-by use of the GPU by whatever site is open on
// the machine.
func (s *Server) admit(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Origin") != "" {
		writeError(w, http.StatusForbidden, "browser requests are not accepted")
		return false
	}
	if s.cfg.LocalAPIToken == "" && !hostIsAddress(r.Host) {
		writeError(w, http.StatusForbidden, "host not allowed")
		return false
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	return true
}

// hostIsAddress reports whether a Host header names localhost or an IP literal.
// DNS rebinding needs a hostname the attacker controls, so without a token the
// endpoint only answers to names that cannot be rebound. With a token the check
// is unnecessary: a rebound page still cannot present it.
func hostIsAddress(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return net.ParseIP(host) != nil
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// authorized reports whether the request may use the local endpoint. When no
// local_api_token is configured the endpoint is open (intended for loopback
// binds); otherwise a matching bearer token is required, compared in constant
// time.
func (s *Server) authorized(r *http.Request) bool {
	want := s.cfg.LocalAPIToken
	if want == "" {
		return true
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || h[:len(prefix)] != prefix {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(h[len(prefix):]), []byte(want)) == 1
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w, r) {
		return
	}

	type modelEntry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	type response struct {
		Object string       `json:"object"`
		Data   []modelEntry `json:"data"`
	}

	names := s.cfg.AvailableModels()
	entries := make([]modelEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, modelEntry{
			ID:      name,
			Object:  "model",
			OwnedBy: "local",
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response{Object: "list", Data: entries})
}
