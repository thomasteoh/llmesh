package admin

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"llmesh/router/internal/clientip"
)

// rateLimiter holds token buckets for admin endpoints, keyed by whatever is
// being limited: an address on a route, or an account.
type rateLimiter struct {
	mu      sync.Mutex
	clients map[string]*clientEntry
	window  time.Duration
	cleanup time.Duration
}

type clientEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

func newRateLimiter(window time.Duration, cleanupEvery time.Duration) *rateLimiter {
	rl := &rateLimiter{
		clients: make(map[string]*clientEntry),
		window:  window,
		cleanup: cleanupEvery,
	}
	go rl.reap()
	return rl
}

// reap periodically evicts buckets not seen within the cleanup window so the
// map cannot grow without bound (especially important since a spoofed or
// high-cardinality client key set would otherwise accumulate forever).
func (rl *rateLimiter) reap() {
	ticker := time.NewTicker(rl.cleanup)
	defer ticker.Stop()
	for range ticker.C {
		cutoff := time.Now().Add(-rl.cleanup)
		rl.mu.Lock()
		for k, e := range rl.clients {
			if e.lastSeen.Before(cutoff) {
				delete(rl.clients, k)
			}
		}
		rl.mu.Unlock()
	}
}

// Allow takes a token from key's bucket and reports whether there was one. The
// bucket refills at perWindow and holds burst.
func (rl *rateLimiter) Allow(key string, perWindow float64, burst int) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.entry(key, perWindow, burst).Allow()
}

// Blocked reports whether key's bucket is empty, without taking from it.
func (rl *rateLimiter) Blocked(key string, perWindow float64, burst int) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.entry(key, perWindow, burst).Tokens() < 1
}

func (rl *rateLimiter) entry(key string, perWindow float64, burst int) *rate.Limiter {
	e, ok := rl.clients[key]
	if !ok {
		e = &clientEntry{limiter: rate.NewLimiter(rate.Limit(perWindow/rl.window.Seconds()), max(burst, 1))}
		rl.clients[key] = e
	}
	e.lastSeen = time.Now()
	return e.limiter
}

// rateKeyIP is the address a caller is limited by. One IPv6 customer is
// routinely given a whole /64, so limiting single addresses would limit
// nothing.
func rateKeyIP(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return ip
	}
	p, _ := addr.WithZone("").Prefix(64)
	return p.String()
}

// clientIP returns the request's client IP. X-Forwarded-For is honoured only
// behind trusted proxies, and then only the entry they added; see
// clientip.From.
func (a *Admin) clientIP(r *http.Request) string {
	if clientip.Extra(r, a.proxyHops) {
		a.warnXFF.Do(func() {
			a.log.Warn("admin: X-Forwarded-For has more entries than trusted_proxy_hops; if there are more proxies in front of the router, raise it, or callers will be seen as the proxy",
				"trusted_proxy_hops", a.proxyHops, "using", clientip.From(r, a.proxyHops))
		})
	}
	return clientip.From(r, a.proxyHops)
}

// isSecure reports whether the request reached the router over TLS, either
// directly or (when trustProxy is set) via a proxy that terminated TLS and set
// X-Forwarded-Proto. Used to decide the session cookie's Secure flag.
func (a *Admin) isSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return a.trustProxy && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// requireRateLimit returns a middleware that allows each address limit
// requests a minute to the route it wraps. Routes do not share a budget.
func (a *Admin) requireRateLimit(next http.HandlerFunc, limit float64) http.HandlerFunc {
	if a.rateLimiter == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		key := "ip " + rateKeyIP(a.clientIP(r)) + " " + r.Pattern
		if !a.rateLimiter.Allow(key, limit, int(limit)) {
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next(w, r)
	}
}

// limitPosts applies requireRateLimit to submissions only, so that opening a
// sign-in form does not use up attempts at it.
func (a *Admin) limitPosts(next http.HandlerFunc, limit float64) http.HandlerFunc {
	limited := a.requireRateLimit(next, limit)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next(w, r)
			return
		}
		limited(w, r)
	}
}

// Failed password sign-ins allowed per account, whatever address they come
// from: a run of 15, then one a minute.
const (
	accountFailBurst     = 15
	accountFailPerMinute = 1
)

// passwordBlocked reports whether an account has had too many failed password
// sign-ins. An address with a live session for the account is exempt, so that
// guessing at an account does not lock its owner out from where they work.
// Unknown usernames are limited too, or the difference would reveal them.
func (a *Admin) passwordBlocked(username, ip string) bool {
	return a.rateLimiter != nil &&
		a.rateLimiter.Blocked(accountKey(username), accountFailPerMinute, accountFailBurst) &&
		!a.state.hasSessionFrom(username, ip)
}

func (a *Admin) passwordFailed(username string) {
	if a.rateLimiter != nil {
		a.rateLimiter.Allow(accountKey(username), accountFailPerMinute, accountFailBurst)
	}
}

// accountKey is hashed so a long username cannot make a long key.
func accountKey(username string) string { return "account " + HashSecret(username) }
