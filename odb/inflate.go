package odb

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"sync"

	"compress/zlib"

	"github.com/go-vcs/gitproto/packfile"
)

// budget bounds the bytes one call inflates or reconstructs, over a whole delta
// chain: a chain of small deltas must not add up to an unbounded amount of work.
type budget struct{ left int64 }

func (b *budget) take(n uint64) error {
	if n > uint64(math.MaxInt64) || int64(n) > b.left {
		return limitf("call would inflate more than the %d bytes it has left", b.left)
	}
	b.left -= int64(n)
	return nil
}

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

func newInflater(r io.Reader) (*inflater, error) {
	in, _ := inflaterPool.Get().(*inflater)
	if in == nil {
		in = &inflater{br: bufio.NewReaderSize(nil, 16<<10)}
	}
	in.br.Reset(r)
	if in.zr == nil {
		zr, err := zlib.NewReader(in.br)
		if err != nil {
			return nil, corrupt("zlib header: %v", err)
		}
		in.zr = zr
	} else if err := in.zr.(zlib.Resetter).Reset(in.br, nil); err != nil {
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
			return nil, corrupt("inflate: %v", err)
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
			return nil, corrupt("inflate: %v", err)
		}
	}
	return nil, corrupt("inflate made no progress")
}
