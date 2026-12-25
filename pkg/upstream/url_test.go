package upstream

import "testing"

func TestJoinURL(t *testing.T) {
	const chat = "/v1/chat/completions"
	cases := []struct{ base, path, want string }{
		{"http://h:8080", chat, "http://h:8080" + chat},
		{"http://h:8080/", chat, "http://h:8080" + chat},
		{"http://h:8080/v1", chat, "http://h:8080" + chat},
		{"http://h:8080/v1/", chat, "http://h:8080" + chat},
		{"http://h:8080" + chat, chat, "http://h:8080" + chat},
		{"http://h/llama", chat, "http://h/llama" + chat},
		{"http://h/llama/v1", "/health", "http://h/llama/health"},
	}
	for _, c := range cases {
		if got := JoinURL(c.base, c.path); got != c.want {
			t.Errorf("JoinURL(%q, %q) = %q, want %q", c.base, c.path, got, c.want)
		}
	}
}
