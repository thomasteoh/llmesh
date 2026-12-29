// Package respcache keeps finished answers for a while, to repeat them to the
// same user when they ask exactly the same again. It lives in memory only, so
// no prompt or answer is written to disk and a restart empties it.
package respcache

import (
	"container/list"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"llmesh/pkg/types"
)

const (
	maxEntryBytes = 1 << 20
	chunkOverhead = 300 // of a ChunkMsg, beyond the text it carries
)

type entry struct {
	key    string
	chunks []types.ChunkMsg
	bytes  int
	at     time.Time
}

// Cache holds answers by key, dropping the least recently used beyond its size.
type Cache struct {
	mu       sync.Mutex
	entries  map[string]*list.Element
	order    *list.List // of *entry, most recently used first
	bytes    int
	maxBytes int

	hits, misses atomic.Int64
}

func New() *Cache {
	return &Cache{entries: map[string]*list.Element{}, order: list.New(), maxBytes: types.DefaultOptimizationTuning().ResponseCacheMB << 20}
}

// Get returns the answer stored under key if it is no older than maxAge. The
// chunks are shared: they must not be changed.
func (c *Cache) Get(key string, maxAge time.Duration) (chunks []types.ChunkMsg, age time.Duration, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.entries[key]; el != nil {
		e := el.Value.(*entry)
		if age = time.Since(e.at); age <= maxAge {
			c.order.MoveToFront(el)
			c.hits.Add(1)
			return e.chunks, age, true
		}
	}
	c.misses.Add(1)
	return nil, 0, false
}

func (c *Cache) put(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.entries[e.key]; old != nil {
		c.remove(old)
	}
	c.entries[e.key] = c.order.PushFront(e)
	c.bytes += e.bytes
	c.fit()
}

func (c *Cache) fit() {
	for c.bytes > c.maxBytes && c.order.Len() > 0 {
		c.remove(c.order.Back())
	}
}

// SetMaxBytes changes how much the cache may hold.
func (c *Cache) SetMaxBytes(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxBytes = n
	c.fit()
}

func (c *Cache) remove(el *list.Element) {
	e := c.order.Remove(el).(*entry)
	delete(c.entries, e.key)
	c.bytes -= e.bytes
}

// Expire drops answers older than maxAge; 0 drops all.
func (c *Cache) Expire(maxAge time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.order.Back(); el != nil; {
		prev := el.Prev()
		if time.Since(el.Value.(*entry).at) > maxAge || maxAge == 0 {
			c.remove(el)
		}
		el = prev
	}
}

// Stats reports lookups since start, and what is held now.
func (c *Cache) Stats() (hits, misses int64, entries, bytes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits.Load(), c.misses.Load(), len(c.entries), c.bytes
}

// Record starts collecting an answer to store under key.
func (c *Cache) Record(key string) *Recording { return &Recording{cache: c, key: key} }

// Recording collects one answer's chunks and stores them once it is complete.
// It is used by one goroutine at a time.
type Recording struct {
	cache  *Cache
	key    string
	chunks []types.ChunkMsg
	// text is the end of the last chunk, still being added to: one string per
	// token would copy the whole answer each time.
	text  strings.Builder
	bytes int
	off   bool // too large, or finished
}

// flush gives the last chunk the text gathered for it.
func (r *Recording) flush() {
	if r.text.Len() == 0 {
		return
	}
	if last := &r.chunks[len(r.chunks)-1]; last.Delta != "" {
		last.Delta += r.text.String()
	} else {
		last.ReasoningDelta += r.text.String()
	}
	r.text.Reset()
}

// Reset forgets the attempt so far, when another replaces it.
func (r *Recording) Reset() {
	r.chunks, r.bytes = nil, 0
	r.text.Reset()
}

// Add takes the next chunk. Only an answer that ran to its proper end is kept.
func (r *Recording) Add(c types.ChunkMsg) {
	if r.off {
		return
	}
	if c.Requeued {
		r.Reset()
		return
	}
	size := len(c.Delta) + len(c.ReasoningDelta) + len(c.ToolCallsDelta) + len(c.Native) + len(c.NativeBody)
	if size == 0 && !c.Done {
		return // a keep-alive
	}
	if r.bytes += size; r.bytes > maxEntryBytes {
		r.Reset()
		r.off = true
		return
	}
	if n := len(r.chunks); n > 0 && plainText(c) && plainText(r.chunks[n-1]) && (c.Delta == "") == (r.chunks[n-1].Delta == "") {
		// One chunk per token would take far more room than the text.
		r.text.WriteString(c.Delta)
		r.text.WriteString(c.ReasoningDelta)
	} else {
		r.flush()
		r.chunks = append(r.chunks, c)
		r.bytes += chunkOverhead
	}
	if !c.Done {
		return
	}
	r.off = true
	switch c.FinishReason {
	case "stop", "tool_calls", "length":
		if c.Error == "" {
			r.cache.put(&entry{key: r.key, chunks: r.chunks, bytes: r.bytes, at: time.Now()})
		}
	}
	r.chunks = nil
}

// plainText reports whether c carries either answer text or reasoning alone.
func plainText(c types.ChunkMsg) bool {
	return !c.Done && len(c.ToolCallsDelta) == 0 && c.Native == "" && len(c.NativeBody) == 0 && (c.Delta == "") != (c.ReasoningDelta == "")
}
