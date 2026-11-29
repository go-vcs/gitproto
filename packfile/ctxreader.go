package packfile

import (
	"context"
	"errors"
	"io"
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

// readChunk bounds what one source read may take: the buffer a read that was
// abandoned keeps writing into.
const readChunk = 64 << 10

// ctxReader makes a blocking Read of the source return when ctx ends. The
// read itself cannot be interrupted for a plain io.Reader: it runs in its own
// goroutine, into a buffer of its own, and is abandoned when ctx ends (the
// goroutine ends when the source's read returns; a source with a
// SetReadDeadline, as a net.Conn, is also given the context's deadline so that
// it returns). The source must not be used again after a Read returned an
// error from the context.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
	buf []byte
}

type readResult struct {
	n   int
	err error
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := ctxError(c.ctx); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if c.buf == nil {
		c.buf = make([]byte, readChunk)
	}
	buf := c.buf[:min(len(p), readChunk)]
	ch := make(chan readResult, 1)
	go func() {
		n, err := c.r.Read(buf)
		ch <- readResult{n, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil && res.err != io.EOF {
			if err := ctxError(c.ctx); err != nil {
				return 0, err
			}
		}
		copy(p, buf[:res.n])
		return res.n, res.err
	case <-c.ctx.Done():
		// The abandoned read still owns buf: never hand it out again.
		c.buf = nil
		return 0, ctxError(c.ctx)
	}
}

// withContext returns r bounded by ctx, and a function that undoes the read
// deadline set on a source that has one.
func withContext(ctx context.Context, r io.Reader) (io.Reader, func()) {
	undo := func() {}
	if d, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
		if dl, ok := ctx.Deadline(); ok {
			if d.SetReadDeadline(dl) == nil {
				undo = func() { _ = d.SetReadDeadline(time.Time{}) }
			}
		}
	}
	return &ctxReader{ctx: ctx, r: r}, undo
}
