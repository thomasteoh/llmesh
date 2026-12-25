// Package upstream holds what the client and the shim share for talking to
// the HTTP servers behind them.
package upstream

import "strings"

// JoinURL appends path, a server-root path such as /v1/chat/completions, to a
// configured base URL. Users write the base in several ways: with a trailing
// slash, ending in /v1 (as OpenAI SDKs take it), or as the whole endpoint
// already. All of them, and a base with its own path prefix, give one URL.
func JoinURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, path) {
		return base
	}
	return strings.TrimSuffix(base, "/v1") + path
}
