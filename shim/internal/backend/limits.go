package backend

import (
	"context"
	"fmt"
	"io"
	"time"
)

const (
	defaultTimeout     = 30 * time.Minute
	defaultIdleTimeout = 5 * time.Minute
)

// limit is a context that ends when a request has run too long in all, or,
// for a stream, when nothing has come from the backend for too long.
type limit struct {
	context.Context
	outer  context.Context
	idle   *time.Timer // nil when only the total is limited
	every  time.Duration
	cancel context.CancelFunc
}

func newLimit(outer context.Context, spec *Spec, stream bool) *limit {
	total, idle := spec.Timeout, spec.IdleTimeout
	if total <= 0 {
		total = defaultTimeout
	}
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	ctx, cancelTotal := context.WithTimeoutCause(outer, total, fmt.Errorf("backend did not finish within %v", total))
	ctx, cancel := context.WithCancelCause(ctx)
	l := &limit{Context: ctx, outer: outer, every: idle}
	if stream {
		l.idle = time.AfterFunc(idle, func() { cancel(fmt.Errorf("backend sent nothing for %v", idle)) })
	}
	l.cancel = func() {
		if l.idle != nil {
			l.idle.Stop()
		}
		cancel(nil)
		cancelTotal()
	}
	return l
}

// alive notes that the backend sent something.
func (l *limit) alive() {
	if l.idle != nil && l.Err() == nil {
		l.idle.Reset(l.every)
	}
}

// explain replaces the error a cancelled request ends with by which limit
// ended it.
func (l *limit) explain(err error) error {
	if err != nil && l.Err() != nil && l.outer.Err() == nil {
		return context.Cause(l)
	}
	return err
}

// reader notes each read from r as a sign of life.
func (l *limit) reader(r io.Reader) io.Reader { return aliveReader{r, l} }

type aliveReader struct {
	io.Reader
	l *limit
}

func (a aliveReader) Read(p []byte) (int, error) {
	n, err := a.Reader.Read(p)
	if n > 0 {
		a.l.alive()
	}
	return n, err
}
