package odb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"compress/zlib"

	"github.com/go-vcs/gitproto/packfile"
)

// budget bounds the bytes one call inflates or reconstructs, over a whole delta
// chain: a chain of small deltas must not add up to an unbounded amount of work.
//
// Two counters, because they bound two different costs. left is charged the
// bytes inflated (the declared size of every entry read: a base and the delta
// payloads), which is what a decompression bomb inflates. work is charged the
// bytes materialised by applying deltas (the size of each intermediate result),
// which grows with depth x size on an ordinary chain and bounds the copying a
// hostile chain of tiny deltas over one big base can make a call do.
//
// shared, when it is not nil, is what the caller of ReadWithin has left for the
// delta chains of several calls.
type budget struct {
	left, work int64
	shared     *int64
}

// LinkWork is what a link of a delta chain counts for in ReadWithin, on top of
// its bytes: finding the entry and reading its header.
const LinkWork = 64

// takeShared charges n bytes to what the caller has left, if it said.
func (b *budget) takeShared(n uint64) error {
	if b.shared != nil {
		if n > uint64(math.MaxInt64) || int64(n) > *b.shared {
			return limitf("the caller has %d bytes of delta work left", *b.shared)
		}
		*b.shared -= int64(n)
	}
	return nil
}

// takeChain charges the stored side of a chain, known from its headers: the
// size of every entry, and LinkWork for each delta. The entries below a cached
// base are charged too, although the call did not read them.
func (b *budget) takeChain(c chain) error {
	if c.hit != nil {
		if err := b.takeShared(c.hit.stored + LinkWork*uint64(c.hit.depth-1)); err != nil {
			return err
		}
	}
	for _, st := range c.steps {
		if err := b.takeShared(st.h.size); err != nil {
			return err
		}
		if st.h.kind == kindOfsDelta || st.h.kind == kindRefDelta {
			if err := b.takeShared(LinkWork); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *budget) take(n uint64) error {
	if n > uint64(math.MaxInt64) || int64(n) > b.left {
		return limitf("call would inflate more than the %d bytes it has left", b.left)
	}
	b.left -= int64(n)
	return nil
}

// takeWork charges n bytes of delta application.
func (b *budget) takeWork(n uint64) error {
	if n > uint64(math.MaxInt64) || int64(n) > b.work {
		return limitf("call would apply deltas over more than the %d bytes it has left", b.work)
	}
	b.work -= int64(n)
	return nil
}

// guard is the source a zlib stream reads from. It checks the context on every
// read of the underlying file, so a stream that produces no output (empty
// stored blocks, which compress/flate consumes inside one Read call) still
// notices a deadline, and it refuses to hand over more than left bytes, so the
// compressed input one entry may consume is bounded by what it declares.
type guard struct {
	ctx  context.Context
	r    io.Reader
	left int64
}

func (g *guard) Read(p []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, &ctxError{err}
	}
	if g.left <= 0 {
		return 0, limitf("compressed stream is longer than its declared size allows")
	}
	if int64(len(p)) > g.left {
		p = p[:g.left]
	}
	n, err := g.r.Read(p)
	g.left -= int64(n)
	return n, err
}

// compressedBound is the most compressed bytes a stream of size inflated bytes
// may occupy: deflate's worst case is a few bytes per 64 KiB stored block, so
// an eighth plus a constant is generous.
func compressedBound(size uint64) int64 {
	if size > uint64(math.MaxInt32) {
		size = math.MaxInt32
	}
	return int64(size) + int64(size)/8 + 1024
}

// inflateErr maps an error of the zlib reader: the context's and a limit
// refusal of the guard pass through, anything else is a corrupt stream.
func inflateErr(ctx context.Context, err error) error {
	if p := passErr(ctx, err); p != nil {
		return p
	}
	return corrupt("inflate: %v", err)
}

// passErr is the error a stream failure must keep as it is, or nil when the
// failure is the stream's own (corrupt data).
func passErr(_ context.Context, err error) error {
	var ce *ctxError
	if errors.As(err, &ce) {
		return ce.err
	}
	if errors.Is(err, packfile.ErrLimit) {
		return err
	}
	return nil
}

// ctxError carries the context's error through the zlib reader, which would
// otherwise make it look like a corrupt stream.
type ctxError struct{ err error }

func (e *ctxError) Error() string { return e.err.Error() }
func (e *ctxError) Unwrap() error { return e.err }

func limitf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", packfile.ErrLimit, fmt.Sprintf(format, a...))
}

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: %s", packfile.ErrCorrupt, fmt.Sprintf(format, a...))
}

// inflater is a pooled zlib reader over a pooled bufio reader (flate wants an
// io.ByteReader, and a non-ByteReader would get a fresh 4 KiB bufio per object).
type inflater struct {
	br *bufio.Reader
	zr io.ReadCloser
}

var inflaterPool sync.Pool

func newInflater(ctx context.Context, r io.Reader) (*inflater, error) {
	in, _ := inflaterPool.Get().(*inflater)
	if in == nil {
		in = &inflater{br: bufio.NewReaderSize(nil, 16<<10)}
	}
	in.br.Reset(r)
	var err error
	if in.zr == nil {
		var zr io.ReadCloser
		if zr, err = zlib.NewReader(in.br); err == nil {
			in.zr = zr
		}
	} else {
		err = in.zr.(zlib.Resetter).Reset(in.br, nil)
	}
	if err != nil {
		if p := passErr(ctx, err); p != nil {
			return nil, p
		}
		return nil, corrupt("zlib header: %v", err)
	}
	return in, nil
}

func (in *inflater) release() {
	in.br.Reset(nil)
	inflaterPool.Put(in)
}

// readExact reads the rest of a zlib stream, which must hold exactly want more
// bytes after prefix, and returns prefix followed by them. The buffer grows with
// the data actually produced, so a header that lies about its size costs
// nothing, and a stream that inflates past want is refused at the first extra
// byte: a decompression bomb is cut off at the declared size. The stream must
// then end cleanly (its adler32 is checked by compress/zlib).
func readExact(ctx context.Context, zr io.Reader, prefix []byte, want uint64) ([]byte, error) {
	total := uint64(len(prefix)) + want
	if total > math.MaxInt32 {
		return nil, limitf("object of %d bytes", total)
	}
	c := total
	if c > 32<<10 {
		c = 32 << 10
	}
	buf := make([]byte, len(prefix), c)
	copy(buf, prefix)
	zero := 0
	for uint64(len(buf)) < total {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(buf) == cap(buf) {
			nc := uint64(cap(buf)) * 2
			if nc > total {
				nc = total
			}
			nb := make([]byte, len(buf), nc)
			copy(nb, buf)
			buf = nb
		}
		n, err := zr.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, inflateErr(ctx, err)
		}
		if n == 0 {
			if zero++; zero > 100 {
				return nil, corrupt("inflate made no progress")
			}
		} else {
			zero = 0
		}
	}
	if uint64(len(buf)) != total {
		return nil, corrupt("object inflated to %d bytes, declared %d", len(buf), total)
	}
	var one [1]byte
	for zero = 0; zero < 100; zero++ {
		n, err := zr.Read(one[:])
		if n > 0 {
			return nil, corrupt("object inflates past its declared %d bytes", total)
		}
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, inflateErr(ctx, err)
		}
	}
	return nil, corrupt("inflate made no progress")
}
