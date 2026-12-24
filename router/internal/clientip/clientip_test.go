package clientip

import (
	"net/http/httptest"
	"testing"
)

func TestFrom(t *testing.T) {
	for _, tc := range []struct {
		name  string
		xff   []string
		hops  int
		want  string
		extra bool
	}{
		{"header ignored without a trusted proxy", []string{"6.6.6.6"}, 0, "192.0.2.1", false},
		{"no header", nil, 1, "192.0.2.1", false},
		{"one proxy", []string{"203.0.113.9"}, 1, "203.0.113.9", false},
		{"client-sent entry is not believed", []string{"6.6.6.6, 203.0.113.9"}, 1, "203.0.113.9", true},
		{"proxy added its own header line", []string{"6.6.6.6", "203.0.113.9"}, 1, "203.0.113.9", true},
		{"two proxies", []string{"203.0.113.9, 10.0.0.2"}, 2, "203.0.113.9", false},
		{"skipped a proxy", []string{"6.6.6.6"}, 2, "192.0.2.1", false},
		{"with port", []string{"203.0.113.9:4711"}, 1, "203.0.113.9", false},
		{"bracketed IPv6", []string{"[2001:db8::1]:443"}, 1, "2001:db8::1", false},
		{"not an address", []string{"unknown"}, 1, "192.0.2.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = "192.0.2.1:5555"
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := From(r, tc.hops); got != tc.want {
				t.Errorf("From = %q, want %q", got, tc.want)
			}
			if got := Extra(r, tc.hops); got != tc.extra {
				t.Errorf("Extra = %v, want %v", got, tc.extra)
			}
		})
	}
}
