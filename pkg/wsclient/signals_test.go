package wsclient

import (
	"syscall"
	"testing"
	"time"
)

func TestShutdownSignals(t *testing.T) {
	ctx, force := ShutdownSignals()
	wait := func(what string, c <-chan struct{}) {
		t.Helper()
		syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		select {
		case <-c:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not follow the signal", what)
		}
	}
	wait("shutdown", ctx.Done())
	select {
	case <-force:
		t.Fatal("one signal ended the drain")
	case <-time.After(50 * time.Millisecond):
	}
	wait("the end of the drain", force)
}
