package health

import (
	"fmt"
	"testing"
	"time"
)

// One backend crash fails every request in flight at once. That is one
// outage and should cost one FirstCooldown.
func TestOneCrashIsOneTrip(t *testing.T) {
	for _, inFlight := range []int{3, 4, 6, 8} {
		now := time.Unix(1000, 0)
		b := NewBreaker(nil)
		b.now = func() time.Time { return now }
		for i := 0; i < inFlight; i++ {
			b.Failure("m", fmt.Sprint(i))
		}
		if got := b.OpenUntil("m").Sub(now); got != FirstCooldown {
			t.Errorf("%d requests in flight at the crash: withdrawn for %v, want %v", inFlight, got, FirstCooldown)
		}
	}
}

// The attempts of one request say one thing about the model.
func TestRetriesOfOneRequestCountOnce(t *testing.T) {
	b := NewBreaker(nil)
	for range 5 {
		b.Failure("m", "same")
	}
	b.Failure("m", "second")
	if b.Open("m") {
		t.Error("two requests withdrew the model")
	}
	if !b.Failure("m", "third") {
		t.Error("three requests did not")
	}
}
