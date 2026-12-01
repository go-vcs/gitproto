package packfile

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// within fails the test, instead of hanging it, when f does not return.
func within(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal("did not return: a failure was ignored and the loop went on")
	}
}

// A file that cannot be opened is an error and a nil interface, never a typed
// nil a caller would go on to use.
func TestOpenFailuresAreNil(t *testing.T) {
	missing := t.TempDir() + "/absent"
	if f, err := openTemp(missing, "x-*"); err == nil || f != nil {
		t.Errorf("openTemp in a missing dir: %v, %v", f, err)
	}
	if f, err := openPack(missing + "/p.pack"); err == nil || f != nil {
		t.Errorf("openPack of a missing file: %v, %v", f, err)
	}
}

type countReader struct{ n int }

func (c *countReader) Read([]byte) (int, error) { c.n++; return 0, io.EOF }

// An empty read asks nothing of the source.
func TestStreamEmptyRead(t *testing.T) {
	src := &countReader{}
	s := newStream(src, io.Discard, sha1.New(), 1<<20)
	if n, err := s.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = %d, %v", n, err)
	}
	if src.n != 0 {
		t.Errorf("the source was read %d times for an empty read", src.n)
	}
}

// A source that ends inside the pack gives io.ErrUnexpectedEOF itself, not a
// bare io.EOF a caller would take for a clean end.
func TestStreamEndIsUnexpected(t *testing.T) {
	s := newStream(bytes.NewReader(nil), io.Discard, sha1.New(), 1<<20)
	if _, err := s.ReadByte(); err != io.ErrUnexpectedEOF {
		t.Errorf("ReadByte on a short source: %v", err)
	}
	if _, err := s.Read(make([]byte, 4)); err != io.ErrUnexpectedEOF {
		t.Errorf("Read on a short source: %v", err)
	}
}

// A failing source ends a Read; it is not retried for ever.
func TestStreamReadFailure(t *testing.T) {
	s := newStream(&boomReader{r: bytes.NewReader([]byte("x")), at: 1}, io.Discard, sha1.New(), 1<<20)
	within(t, 10*time.Second, func() {
		if _, err := s.Read(make([]byte, 4)); !errors.Is(err, errBoom) {
			t.Errorf("Read: %v", err)
		}
	})
}

// sleepReader sleeps on its first Read and returns no data.
type sleepReader time.Duration

func (s sleepReader) Read([]byte) (int, error) {
	time.Sleep(time.Duration(s))
	return 0, io.EOF
}

// A cancelled context and an expired timeout end Index between objects.
func TestIndexStopsBetweenObjects(t *testing.T) {
	pack, st := faultPack(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	within(t, 10*time.Second, func() {
		if _, err := Index(ctx, bytes.NewReader(pack), t.TempDir(), st, Limits{}); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled: %v", err)
		}
		// The source is slow once, so that the deadline has passed
		// whatever the resolution of the clock.
		slow := io.MultiReader(sleepReader(50*time.Millisecond), bytes.NewReader(pack))
		if _, err := Index(context.Background(), slow, t.TempDir(), st, Limits{Timeout: time.Millisecond}); !errors.Is(err, ErrLimit) {
			t.Errorf("expired: %v", err)
		}
	})
}

func TestIndexRefusesBadLimits(t *testing.T) {
	pack, st := faultPack(t)
	_, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{MaxObjects: -1})
	if err == nil || errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "negative limit") {
		t.Errorf("negative limit: %v", err)
	}
}

type wrappedTimeout struct{ error }

func (wrappedTimeout) Timeout() bool   { return true }
func (e wrappedTimeout) Unwrap() error { return e.error }

// An error that is a limit, a cancellation or a timeout stays what it is, even
// when it also wraps an error the pack-corruption rules would claim.
func TestWrapInflatePassesThrough(t *testing.T) {
	for name, in := range map[string]error{
		"limit":    fmt.Errorf("%w: %w", ErrLimit, io.ErrUnexpectedEOF),
		"canceled": fmt.Errorf("%w: %w", context.Canceled, io.ErrUnexpectedEOF),
		"timeout":  wrappedTimeout{io.ErrUnexpectedEOF},
	} {
		got := wrapInflate(in)
		if got != in {
			t.Errorf("%s: %v became %v", name, in, got)
		}
		if errors.Is(got, ErrCorrupt) {
			t.Errorf("%s: reported as corruption", name)
		}
	}
}

// A second entry whose zlib header is bad is a corrupt pack: the stream is
// reset for each entry and the reset's own error is read.
func TestSecondEntryBadZlibHeader(t *testing.T) {
	one := buildPack(pobj{typ: 3, data: []byte("x")})
	pack := buildPack(pobj{typ: 3, data: []byte("x")}, pobj{typ: 3, data: []byte("y")})
	off := len(one) - sha1.Size
	bad := append([]byte(nil), pack...)
	bad[off+1] = 0xff
	within(t, 10*time.Second, func() {
		_, err := Index(context.Background(), bytes.NewReader(bad), t.TempDir(), mapStore{}, Limits{})
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("bad second header: %v", err)
		}
	})
}
