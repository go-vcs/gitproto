package packfile

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// ctxError is the error a call returns once ctx has ended: the Timeout of
// Limits (and a deadline of the caller's context) is a refusal of the pack, a
// cancellation is the caller's own.
func ctxError(ctx context.Context) error {
	err := ctx.Err()
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		return limitErr("timeout")
	}
	return err
}

// ctxReader reads the source in the caller's goroutine, so a Read never
// outlives the call that made it and no goroutine is ever abandoned. What
// makes a blocked Read return when ctx ends is the source itself:
//
//   - a source with SetReadDeadline (a net.Conn) is given the context's
//     deadline, and its deadline is moved to the past when ctx is cancelled;
//   - otherwise a source with Close (an io.PipeReader, an os.File, a
//     net.Conn without deadlines) is closed when ctx ends;
//   - a plain io.Reader cannot be interrupted: ctx is checked between reads,
//     and a Read that blocks forever blocks Index (documented on Index).
//
// The one goroutine involved is context.AfterFunc's, which exists only when
// ctx ends, and stop (called by Index before it returns) waits for it.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := ctxError(c.ctx); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := c.r.Read(p)
	if err != nil && err != io.EOF {
		// A read that failed because ctx ended (the deadline, the close) is
		// the context's error, not the source's.
		if cerr := ctxError(c.ctx); cerr != nil {
			return n, cerr
		}
		// The source's deadline IS the context's, and the source's timer may
		// fire a moment before the context's own: that timeout is the
		// context's deadline, not an error of the source.
		var te interface{ Timeout() bool }
		if dl, ok := c.ctx.Deadline(); ok && errors.As(err, &te) && te.Timeout() && time.Until(dl) < 50*time.Millisecond {
			return n, limitErr("timeout")
		}
	}
	return n, err
}

type readDeadliner interface{ SetReadDeadline(time.Time) error }

// withContext returns r bounded by ctx and the function that ends the
// arrangement: it stops the wake-up, waits for it if it already started, and
// clears the read deadline that was set on the source.
//
// The source's previous deadline cannot be read back (net.Conn has no getter),
// so it is not restored: the deadline is left cleared, and a caller that had
// one re-arms it after Index returns (documented on Index).
func withContext(ctx context.Context, r io.Reader) (io.Reader, func()) {
	var wake func()
	armed := false
	switch s := r.(type) {
	case readDeadliner:
		if dl, ok := ctx.Deadline(); ok && s.SetReadDeadline(dl) == nil {
			armed = true
		}
		wake = func() { _ = s.SetReadDeadline(time.Unix(1, 0)) }
	case io.Closer:
		wake = func() { _ = s.Close() }
	}
	cr := &ctxReader{ctx: ctx, r: r}
	if wake == nil {
		return cr, func() {}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	stop := context.AfterFunc(ctx, func() { defer wg.Done(); wake() })
	return cr, func() {
		if stop() {
			wg.Done() // never ran, never will
		} else {
			wg.Wait() // running or done: its goroutine ends with the wake
		}
		if d, ok := r.(readDeadliner); ok && (armed || ctx.Err() != nil) {
			_ = d.SetReadDeadline(time.Time{})
		}
	}
}
