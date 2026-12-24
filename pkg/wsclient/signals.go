package wsclient

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// ShutdownSignals returns a context that ends at the first SIGTERM or
// interrupt, which starts a graceful shutdown, and a channel that closes at
// the second, which ends the wait for jobs in flight (see Conn.SetDrain).
func ShutdownSignals() (ctx context.Context, force <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	forced := make(chan struct{})
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-sigs
		cancel()
		<-sigs
		close(forced)
	}()
	return ctx, forced
}
