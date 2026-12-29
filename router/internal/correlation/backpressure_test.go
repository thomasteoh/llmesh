package correlation

import (
	"log/slog"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"llmesh/pkg/types"
)

// fill loads the channel to capacity.
func fill(t *testing.T, s *Store, id string) {
	t.Helper()
	for i := 0; i < chanBuffer; i++ {
		if got := s.Send(types.ChunkMsg{RequestID: id, Delta: "x"}); got != SendOK {
			t.Fatalf("priming send %d: got %v, want SendOK", i, got)
		}
	}
}

// Send runs on the read loop of a client serving other callers too, so a
// caller who has stopped reading must not hold it up, and one who is only slow
// must still get everything, in order.
func TestSend_SlowHandlerGetsEverything(t *testing.T) {
	s := New(slog.Default())
	ch := s.Create("r")
	const n = 3 * chanBuffer
	start := time.Now()
	for i := range n {
		if got := s.Send(types.ChunkMsg{RequestID: "r", Delta: strconv.Itoa(i), Done: i == n-1}); got != SendOK {
			t.Fatalf("send %d: %v", i, got)
		}
	}
	if d := time.Since(start); d > SendGrace/2 {
		t.Errorf("sending took %v", d)
	}
	for i := range n {
		if c := <-ch; c.Delta != strconv.Itoa(i) || c.Done != (i == n-1) {
			t.Fatalf("chunk %d is %q", i, c.Delta)
		}
	}
	// Caught up: chunks go straight to the channel again.
	s.Send(types.ChunkMsg{RequestID: "r", Delta: "after"})
	if c := <-ch; c.Delta != "after" {
		t.Errorf("got %q", c.Delta)
	}
	s.Delete("r")
	if _, open := <-ch; open {
		t.Error("not closed")
	}
}

func TestSend_GivesUpOnAHandlerThatStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(slog.New(slog.DiscardHandler))
		ch := s.Create("r")
		fill(t, s, "r")
		send := func() SendResult { return s.Send(types.ChunkMsg{RequestID: "r"}) }
		if got := send(); got != SendOK {
			t.Fatalf("first chunk over: %v", got)
		}
		time.Sleep(SendGrace - time.Second)
		<-ch // still there
		synctest.Wait()
		time.Sleep(SendGrace - time.Second)
		if got := send(); got != SendOK {
			t.Errorf("a slow handler was given up on: %v", got)
		}
		time.Sleep(SendGrace)
		if got := send(); got != SendFull {
			t.Errorf("after %v without a read: %v", SendGrace, got)
		}
		if got := send(); got != SendNotFound {
			t.Errorf("after giving up: %v", got)
		}
		// The handler sees what was buffered and then the end of the channel.
		n := 0
		for range ch {
			n++
		}
		if n != chanBuffer && n != chanBuffer+1 { // the next in line may slip in
			t.Errorf("handler drained %d chunks, want %d", n, chanBuffer)
		}
	})
}

// Deleting the request closes the channel, also while chunks are waiting.
func TestSend_DeletedWhileBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(slog.Default())
		s.Create("r")
		fill(t, s, "r")
		s.Send(types.ChunkMsg{RequestID: "r"})
		s.Delete("r")
		if got := s.Send(types.ChunkMsg{RequestID: "r"}); got != SendNotFound {
			t.Errorf("Send = %v, want SendNotFound", got)
		}
	})
}

func TestSend_BoundsWhatItKeeps(t *testing.T) {
	s := New(slog.New(slog.DiscardHandler))
	s.Create("r")
	n := 0
	for s.Send(types.ChunkMsg{RequestID: "r"}) == SendOK {
		n++
	}
	if n < maxSpill || n > maxSpill+chanBuffer+1 {
		t.Errorf("kept %d", n)
	}
}
