package respcache

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
)

func store(c *Cache, key string, chunks ...types.ChunkMsg) {
	r := c.Record(key)
	for _, ch := range chunks {
		r.Add(ch)
	}
}

func text(chunks []types.ChunkMsg) (s string) {
	for _, c := range chunks {
		s += c.ReasoningDelta + "|" + c.Delta
	}
	return s
}

var stop = types.ChunkMsg{Done: true, FinishReason: "stop"}

func TestCache_KeepsWholeAnswers(t *testing.T) {
	c := New()
	d := func(s string) types.ChunkMsg { return types.ChunkMsg{Delta: s} }
	store(c, "ok", types.ChunkMsg{ReasoningDelta: "hm"}, types.ChunkMsg{ReasoningDelta: "m"}, d("a"), types.ChunkMsg{}, d("b"), stop)
	got, _, ok := c.Get("ok", time.Minute)
	if !ok || len(got) != 3 || text(got) != "hmm||ab|" {
		t.Errorf("got %d chunks %q", len(got), text(got))
	}
	store(c, "retried", d("lost"), types.ChunkMsg{Requeued: true}, d("kept"), stop)
	if got, _, _ := c.Get("retried", time.Minute); text(got) != "|kept|" {
		t.Errorf("after a retry: %q", text(got))
	}
	store(c, "unfinished", d("a"))
	store(c, "failed", d("a"), types.ChunkMsg{Done: true, Error: "x", FinishReason: "stop"})
	store(c, "odd end", d("a"), types.ChunkMsg{Done: true, FinishReason: "cancelled"})
	store(c, "huge", d(strings.Repeat("x", maxEntryBytes+1)), stop)
	for _, k := range []string{"unfinished", "failed", "odd end", "huge"} {
		if _, _, ok := c.Get(k, time.Minute); ok {
			t.Errorf("kept the %s answer", k)
		}
	}
}

func TestCache_AgeAndSize(t *testing.T) {
	c := New()
	store(c, "a", stop)
	time.Sleep(5 * time.Millisecond)
	if _, _, ok := c.Get("a", time.Millisecond); ok {
		t.Error("returned an answer older than asked for")
	}
	c.SetMaxBytes(5000)
	for i := range 20 {
		store(c, fmt.Sprint(i), types.ChunkMsg{Delta: strings.Repeat("x", 500)}, stop)
		c.Get("0", time.Minute) // in use, so it stays
	}
	_, _, n, bytes := c.Stats()
	if bytes > 5000 || n == 0 {
		t.Errorf("%d entries, %d bytes", n, bytes)
	}
	if _, _, ok := c.Get("0", time.Minute); !ok {
		t.Error("dropped the answer used most recently")
	}
	c.SetMaxBytes(1000)
	if _, _, n, bytes := c.Stats(); n > 1 || bytes > 1000 {
		t.Errorf("%d entries, %d bytes after shrinking", n, bytes)
	}
	c.Expire(0)
	if _, _, n, bytes := c.Stats(); n != 0 || bytes != 0 {
		t.Errorf("%d entries, %d bytes after clearing", n, bytes)
	}
}
