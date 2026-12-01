package packfile

import (
	"context"
	"errors"
	"io"
	"os"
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
//   - a blocking *os.File, on which neither a deadline nor a Close ends a Read
//     in progress, is read by one goroutine at a time that the call stops
//     waiting for when ctx ends (readAsync): the one goroutine that can outlive
//     the call, until the source answers;
//   - a plain io.Reader cannot be interrupted: ctx is checked between reads,
//     and a Read that blocks forever blocks Index (documented on Index).
//
// The one goroutine involved is context.AfterFunc's, which exists only when
// ctx ends, and stop (called by Index before it returns) waits for it.
type ctxReader struct {
	ctx   context.Context
	r     io.Reader
	async bool // the source cannot be interrupted: see readAsync
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := ctxError(c.ctx); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	var n int
	var err error
	if c.async {
		n, err = c.readAsync(p)
	} else {
		n, err = c.r.Read(p)
	}
	if err != nil && err != io.EOF {
		// A read that failed because ctx ended (the deadline, the close) is
		// the context's error, not the source's.
		if cerr := ctxError(c.ctx); cerr != nil {
			return n, cerr
		}
		// Anything else is the source's own, including a read deadline the
		// caller armed on it: that is the caller's idle timeout, not ours.
	}
	return n, err
}

// readAsync is the one place a goroutine is given to a Read, and only for a
// source that cannot be interrupted at all: a blocking *os.File (a pipe, stdin)
// has SetReadDeadline, answers ErrNoDeadline, and a Close does not end a Read
// already in progress on it (round 4: a Timeout of 300 ms returned after the
// writer closed). The Read runs on a private buffer, so that a Read still in
// progress when ctx ends never writes into the caller's: the call returns the
// context's error and the goroutine ends when the source answers or is closed
// (the wake-up closes it). It is at most one per call.
func (c *ctxReader) readAsync(p []byte) (int, error) {
	type result struct {
		buf []byte
		err error
	}
	ch := make(chan result, 1)
	buf := make([]byte, len(p))
	go func() {
		n, err := c.r.Read(buf)
		ch <- result{buf[:n], err}
	}()
	select {
	case r := <-ch:
		return copy(p, r.buf), r.err
	case <-c.ctx.Done():
		return 0, ctxError(c.ctx)
	}
}

type readDeadliner interface{ SetReadDeadline(time.Time) error }

// withContext returns r bounded by ctx and the function that ends the
// arrangement: it stops the wake-up, waits for it if it already started, and
// clears the read deadline that was set on the source.
//
// The source's own read deadline is never touched while ctx lives: the
// caller's idle deadline keeps working during the call, and is exactly what it
// was when the call returns. (It used to be replaced by ctx's deadline and
// cleared at the end: an idle deadline of 300 ms became the whole call's
// Timeout, and the caller's was lost.) The wake-up moves the deadline to the
// past when ctx ends, which is the one case where the caller's deadline is
// gone: it cannot be read back (net.Conn has no getter), so it is cleared and
// the call has failed anyway.
func withContext(ctx context.Context, r io.Reader) (io.Reader, func()) {
	var wake func()
	switch s := r.(type) {
	case readDeadliner:
		wake = func() {
			// A blocking *os.File (a pipe, stdin) has the method and answers
			// ErrNoDeadline: the deadline is then not armed, and the only way
			// to end the read is the Close the other branch uses.
			if err := s.SetReadDeadline(time.Unix(1, 0)); err != nil {
				if c, ok := r.(io.Closer); ok {
					_ = c.Close()
				}
			}
		}
	case io.Closer:
		wake = func() { _ = s.Close() }
	}
	cr := &ctxReader{ctx: ctx, r: r}
	// A file that takes no deadline (the probe clears one: a deadline the
	// caller armed on a file is replaced by the context's, as for any source
	// the wake-up reaches).
	if f, ok := r.(*os.File); ok && f.SetReadDeadline(time.Time{}) != nil {
		cr.async = true
	}
	if wake == nil {
		return cr, func() {}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	stop := context.AfterFunc(ctx, func() { defer wg.Done(); wake() })
	return cr, func() {
		if stop() {
			wg.Done() // never ran, never will: the caller's deadline is untouched
			return
		}
		wg.Wait() // running or done: its goroutine ends with the wake
		if d, ok := r.(readDeadliner); ok {
			_ = d.SetReadDeadline(time.Time{}) // the wake moved it to the past
		}
	}
}
