package packwrite

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

var errBoom = errors.New("boom")

type fnReader func([]byte) (int, error)

func (f fnReader) Read(p []byte) (int, error) { return f(p) }

// drainWithin drains v as an entry of at most 1 MiB, failing the test (rather
// than hanging it) when the drain does not end.
func drainWithin(t *testing.T, v *vreader) error {
	t.Helper()
	return within(t, func() error { return v.rest(1<<20, false) })
}

func TestRestIsBounded(t *testing.T) {
	// a source that never ends is refused after dataLen+1 bytes, in both modes
	for _, keep := range []bool{false, true} {
		calls := 0
		endless := fnReader(func(p []byte) (int, error) { calls++; return copy(p, "z"), nil })
		v := newVR(context.Background(), endless, io.Discard)
		err := within(t, func() error { return v.rest(10, keep) })
		if err == nil || !strings.Contains(err.Error(), "more than 10 stored bytes") {
			t.Fatalf("keep %v: rest over an endless source = %v", keep, err)
		}
		if calls != 11 || v.n != 11 {
			t.Fatalf("keep %v: %d reads, %d bytes, want 11 of each", keep, calls, v.n)
		}
	}
}

func TestRestKeepCopiesEverything(t *testing.T) {
	const data = "abcdefghij"
	var out bytes.Buffer
	v := newVR(context.Background(), iotest.OneByteReader(bytes.NewReader([]byte(data))), &out)
	if err := within(t, func() error { return v.rest(int64(len(data)), true) }); err != nil {
		t.Fatalf("rest: %v", err)
	}
	if out.String() != data || v.n != int64(len(data)) || v.crc != crc32.ChecksumIEEE([]byte(data)) {
		t.Fatalf("copied %q, n %d, crc %08x", out.String(), v.n, v.crc)
	}
	// an error ends it too, and is reported
	v = newVR(context.Background(), fnReader(func([]byte) (int, error) { return 0, errBoom }), io.Discard)
	if err := within(t, func() error { return v.rest(10, true) }); !errors.Is(err, errBoom) {
		t.Fatalf("rest over a failing source = %v", err)
	}
}

func TestIdleStreamsHoldNoCallerState(t *testing.T) {
	var out bytes.Buffer
	zw := idleDeflater(zlib.NewWriter(&out))
	zw.Write([]byte("after release"))
	zw.Close()
	if out.Len() != 0 {
		t.Fatalf("a released deflater still writes to its last writer: %d bytes", out.Len())
	}

	reads := 0
	src := fnReader(func(p []byte) (int, error) { reads++; return 0, io.EOF })
	zr, err := zlib.NewReader(bytes.NewReader(emptyZlib))
	if err != nil {
		t.Fatal(err)
	}
	zr.(zlib.Resetter).Reset(src, nil)
	reads = 0
	n, err := io.Copy(io.Discard, idleInflater(zr))
	if err != nil || n != 0 || reads != 0 {
		t.Fatalf("a released inflater: %d bytes, %v, %d reads of its last source", n, err, reads)
	}
}

// within runs f, failing the test when it does not return.
func within[T any](t *testing.T, f func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- f() }()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("a call does not return")
		panic("unreachable")
	}
}

type readRes struct {
	n   int
	err error
}

// rd and rb are Read and ReadByte that cannot hang a test.
func rd(t *testing.T, v *vreader, p []byte) (int, error) {
	t.Helper()
	r := within(t, func() readRes { n, err := (*vreader).Read(v, p); return readRes{n, err} })
	return r.n, r.err
}

func rb(t *testing.T, v *vreader) (byte, error) {
	t.Helper()
	type res struct {
		c   byte
		err error
	}
	r := within(t, func() res { c, err := (*vreader).ReadByte(v); return res{c, err} })
	return r.c, r.err
}

func newVR(ctx context.Context, src io.Reader, out io.Writer) *vreader {
	return &vreader{ctx: ctx, src: src, out: out, buf: make([]byte, 4)}
}

// counting wraps a reader and counts the calls that reach it.
func counting(r io.Reader, calls *int) io.Reader {
	return fnReader(func(p []byte) (int, error) {
		*calls++
		return r.Read(p)
	})
}

func TestWriteChecksItsOwnCount(t *testing.T) {
	f, c := chainFake(3)
	p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Limits: noLimit()})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if len(p.order) < 2 {
		t.Fatalf("plan has %d objects", len(p.order))
	}
	p.order = nil // objects the writer would never reach
	var out bytes.Buffer
	if _, err := p.Write(context.Background(), &out); err == nil {
		t.Fatal("a pack with a missing object was completed")
	}
}

func TestVreaderCopiesAndChecksums(t *testing.T) {
	const data = "abcdefghij"
	var out bytes.Buffer
	v := newVR(context.Background(), iotest.DataErrReader(bytes.NewReader([]byte(data))), &out)
	for i := 0; i < 6; i++ {
		c, err := rb(t, v)
		if err != nil || c != data[i] {
			t.Fatalf("ReadByte %d = %q, %v", i, c, err)
		}
	}
	if err := drainWithin(t, v); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if out.String() != data[:6] {
		t.Fatalf("copied %q, want %q (the bytes after the stream are not copied)", out.String(), data[:6])
	}
	if v.crc != crc32.ChecksumIEEE([]byte(data)) || v.n != int64(len(data)) {
		t.Fatalf("crc %08x n %d: the whole entry must be checksummed", v.crc, v.n)
	}
}

func TestVreaderRead(t *testing.T) {
	calls := 0
	var out bytes.Buffer
	v := newVR(context.Background(), counting(bytes.NewReader([]byte("abcdef")), &calls), &out)
	if n, err := rd(t, v, nil); n != 0 || err != nil || calls != 0 {
		t.Fatalf("empty Read = %d, %v after %d source reads", n, err, calls)
	}
	p := make([]byte, 16)
	n, err := rd(t, v, p)
	if err != nil || string(p[:n]) != "abcd" {
		t.Fatalf("Read = %q, %v", p[:n], err)
	}
}

func TestVreaderSourceError(t *testing.T) {
	// Data arriving together with an error is delivered first; the error comes
	// at the next fill, and the source is not read again after it.
	calls := 0
	src := fnReader(func(p []byte) (int, error) {
		calls++
		return copy(p, "xyz"), errBoom
	})
	v := newVR(context.Background(), src, io.Discard)
	buf := make([]byte, 8)
	n, err := rd(t, v, buf)
	if err != nil || string(buf[:n]) != "xyz" {
		t.Fatalf("first Read = %q, %v", buf[:n], err)
	}
	for i := 0; i < 3; i++ {
		if _, err := rd(t, v, buf); !errors.Is(err, errBoom) {
			t.Fatalf("Read %d = %v, want the source error", i, err)
		}
		if _, err := rb(t, v); !errors.Is(err, errBoom) {
			t.Fatalf("ReadByte %d = %v, want the source error", i, err)
		}
	}
	if calls != 1 {
		t.Fatalf("the source was read %d times, want 1 (the error is sticky)", calls)
	}
	// An error with no data comes at once.
	v = newVR(context.Background(), fnReader(func([]byte) (int, error) { return 0, errBoom }), io.Discard)
	if _, err := rd(t, v, buf); !errors.Is(err, errBoom) {
		t.Fatalf("Read = %v", err)
	}
	if err := drainWithin(t, v); !errors.Is(err, errBoom) {
		t.Fatalf("drain = %v, want the source error", err)
	}
}

func TestVreaderNoProgress(t *testing.T) {
	// A source that returns nothing, then ends: the mutant that skipped the
	// check would see the end instead.
	n := 0
	src := fnReader(func([]byte) (int, error) {
		n++
		if n > 3 {
			return 0, io.EOF
		}
		return 0, nil
	})
	v := newVR(context.Background(), src, io.Discard)
	if _, err := v.Read(make([]byte, 4)); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("Read = %v, want io.ErrNoProgress", err)
	}
	n = 0
	v = newVR(context.Background(), src, io.Discard)
	if _, err := rb(t, v); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("ReadByte = %v, want io.ErrNoProgress", err)
	}
}

func TestVreaderCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	v := newVR(ctx, counting(bytes.NewReader([]byte("abcdefgh")), &calls), io.Discard)
	if _, err := rb(t, v); err != nil {
		t.Fatal(err)
	}
	cancel()
	for i := 0; i < 3; i++ {
		if err := drainWithin(t, v); !errors.Is(err, context.Canceled) {
			t.Fatalf("drain = %v, want context.Canceled", err)
		}
	}
	if calls != 1 {
		t.Fatalf("the source was read %d times after cancel, want none", calls-1)
	}
}

func TestVreaderOutputError(t *testing.T) {
	// The first fill flushes what was consumed; a failing sink stops everything
	// and the source is not read again.
	for _, name := range []string{"Read", "ReadByte", "drain"} {
		calls := 0
		v := newVR(context.Background(), counting(bytes.NewReader([]byte("abcdefghijkl")), &calls), &failWriter{})
		if _, err := rb(t, v); err != nil {
			t.Fatal(err)
		}
		if name == "drain" {
			if err := drainWithin(t, v); !errors.Is(err, errSink) {
				t.Fatalf("drain = %v, want the sink error", err)
			}
			if calls != 1 {
				t.Fatalf("drain: the source was read %d times, want 1", calls)
			}
			continue
		}
		// consume the rest of the 4-byte buffer, then ask for more
		for i := 0; i < 3; i++ {
			if _, err := rb(t, v); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		if name == "Read" {
			_, err = rd(t, v, make([]byte, 4))
		} else {
			_, err = rb(t, v)
		}
		if !errors.Is(err, errSink) {
			t.Fatalf("%s = %v, want the sink error", name, err)
		}
		if calls != 1 {
			t.Fatalf("%s: the source was read %d times, want 1", name, calls)
		}
		if _, err := rb(t, v); !errors.Is(err, errSink) {
			t.Fatalf("%s again = %v, want the sink error", name, err)
		}
	}
}
