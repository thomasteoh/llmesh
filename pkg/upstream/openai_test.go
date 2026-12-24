package upstream

import (
	"strings"
	"testing"
)

func TestSSEData(t *testing.T) {
	for line, want := range map[string]string{
		"data: {}": "{}", "data:{}": "{}", "data:  x": " x", "event: ping": "-", ": comment": "-", "": "-",
	} {
		got, ok := SSEData(line)
		if !ok {
			got = "-"
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}

func TestLineScannerTakesLongLines(t *testing.T) {
	long := strings.Repeat("x", 3<<20)
	s := NewLineScanner(strings.NewReader(long + "\nnext"))
	if !s.Scan() || len(s.Text()) != len(long) || !s.Scan() || s.Text() != "next" {
		t.Errorf("long line not read: %v", s.Err())
	}
}

func TestBodyError(t *testing.T) {
	for body, want := range map[string]struct {
		status int
		text   string
		final  bool
	}{
		`{"code":500,"message":"failed to decode","type":"server_error"}`: {500, "srv returned 500: failed to decode", false},
		`{"code":400,"message":"bad"}`:                                    {400, "srv returned 400: bad", true},
		`{"type":"overloaded_error","message":"Overloaded"}`:              {529, "srv returned 529: Overloaded", true},
		`{"code":"rate_limit_exceeded","message":"slow down"}`:            {429, "srv returned 429: slow down", true},
		`"boom"`: {0, "srv reported an error: boom", false},
	} {
		e := BodyError("srv", []byte(body))
		if e == nil || e.Status != want.status || e.Error() != want.text || e.Final() != want.final {
			t.Errorf("%s: got %+v", body, e)
		}
	}
	for _, none := range []string{"", "null"} {
		if e := BodyError("srv", []byte(none)); e != nil {
			t.Errorf("%q: got %v, want no error", none, e)
		}
	}
}
