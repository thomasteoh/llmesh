package api

import "sync"

// keyCounter counts each API key's requests from admission to the end of the
// answer. The zero value is ready to use.
type keyCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func (k *keyCounter) count(label string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.n[label]
}

// acquire counts one more request for label unless that would exceed limit
// (0 = no limit). release must be called exactly once.
func (k *keyCounter) acquire(label string, limit int) (release func(), ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if limit > 0 && k.n[label] >= limit {
		return nil, false
	}
	if k.n == nil {
		k.n = map[string]int{}
	}
	k.n[label]++
	return func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.n[label]--; k.n[label] <= 0 {
			delete(k.n, label)
		}
	}, true
}
