// Package clientip works out a request's client address, for rate limits,
// audit records, and access policies that match on it.
package clientip

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// From returns the address the request came from. With hops 0 that is the
// socket's peer. Behind hops trusted proxies it is the X-Forwarded-For entry
// the outermost of them added, counted from the right: each proxy appends the
// address it saw, so anything further left was sent by the client itself and
// can say whatever it likes. A header with fewer entries than hops did not
// pass through every proxy, so the peer is used instead.
func From(r *http.Request, hops int) string {
	if hops > 0 {
		if list := forwardedFor(r); len(list) >= hops {
			if ip := parse(list[len(list)-hops]); ip != "" {
				return ip
			}
		}
	}
	return peer(r)
}

// Extra reports whether X-Forwarded-For holds more entries than there are
// trusted proxies: a client sent its own header, or hops is set too low.
func Extra(r *http.Request, hops int) bool {
	return hops > 0 && len(forwardedFor(r)) > hops
}

func forwardedFor(r *http.Request) []string {
	// A proxy may add a second header line rather than extend the first.
	joined := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if joined == "" {
		return nil
	}
	return strings.Split(joined, ",")
}

// parse normalises an entry, dropping a port, brackets, or IPv6 zone.
func parse(s string) string {
	s = strings.TrimSpace(s)
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap().WithZone("").String()
	}
	if ip, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		return ip.Unmap().WithZone("").String()
	}
	return ""
}

func peer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
