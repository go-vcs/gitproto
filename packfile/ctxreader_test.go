package packfile

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

// stalledServer accepts connections and never writes: a client that reads
// from one blocks until its deadline or its close.
func stalledServer(t *testing.T) (dial func() net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback: %v", err)
	}
	var mu sync.Mutex
	var held []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
		mu.Lock()
		for _, c := range held {
			c.Close()
		}
		mu.Unlock()
	})
	return func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
}

// settle waits for the goroutine count to fall back to want.
func settle(t *testing.T, want int) {
	t.Helper()
	var n int
	for i := 0; i < 400; i++ {
		runtime.GC()
		if n = runtime.NumGoroutine(); n <= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	buf := make([]byte, 1<<16)
	buf = buf[:runtime.Stack(buf, true)]
	t.Fatalf("%d goroutines, want %d:\n%s", n, want, buf)
}

func TestStalledTCPCallsLeaveNoGoroutine(t *testing.T) {
	dial := stalledServer(t)
	conns := make([]net.Conn, 20)
	for i := range conns {
		conns[i] = dial()
	}
	time.Sleep(50 * time.Millisecond) // the accept loop has run
	settle(t, runtime.NumGoroutine())
	base := runtime.NumGoroutine()
	for _, c := range conns {
		start := time.Now()
		_, err := Index(context.Background(), c, t.TempDir(), nil, Limits{Timeout: 30 * time.Millisecond})
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("a stalled call: %v, want ErrLimit (timeout)", err)
		}
		if el := time.Since(start); el > 5*time.Second {
			t.Fatalf("a stalled call took %v", el)
		}
	}
	settle(t, base)
}

func TestCancelledTCPCallsLeaveNoGoroutine(t *testing.T) {
	dial := stalledServer(t)
	conns := make([]net.Conn, 50)
	for i := range conns {
		conns[i] = dial()
	}
	time.Sleep(50 * time.Millisecond)
	settle(t, runtime.NumGoroutine())
	base := runtime.NumGoroutine()
	for _, c := range conns {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(5*time.Millisecond, cancel)
		_, err := Index(ctx, c, t.TempDir(), nil, Limits{})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled call: %v, want context.Canceled", err)
		}
	}
	settle(t, base)
}

// deadlineSpy records every read deadline set on it.
type deadlineSpy struct {
	io.Reader
	mu sync.Mutex
	dl []time.Time
}

func (d *deadlineSpy) SetReadDeadline(t time.Time) error {
	d.mu.Lock()
	d.dl = append(d.dl, t)
	d.mu.Unlock()
	return nil
}

func (d *deadlineSpy) last() (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.dl) == 0 {
		return time.Time{}, false
	}
	return d.dl[len(d.dl)-1], true
}

func TestReadDeadlineIsClearedOnReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	spy := &deadlineSpy{Reader: eofReader{}}
	_, undo := withContext(ctx, spy)
	if dl, ok := spy.last(); !ok || dl.IsZero() {
		t.Fatalf("the context's deadline was not set on the source: %v %v", dl, ok)
	}
	undo()
	if dl, ok := spy.last(); !ok || !dl.IsZero() {
		t.Fatalf("the read deadline was left at %v after the call, want cleared", dl)
	}
}

func TestReadDeadlineIsClearedAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	spy := &deadlineSpy{Reader: eofReader{}}
	_, undo := withContext(ctx, spy)
	cancel()
	undo()
	if dl, ok := spy.last(); !ok || !dl.IsZero() {
		t.Fatalf("the read deadline was left at %v after a cancel, want cleared", dl)
	}
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

// A plain reader cannot be interrupted: ctx is checked between reads only.
func TestPlainReaderIsOnlyCheckedBetweenReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r, undo := withContext(ctx, eofReader{})
	defer undo()
	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("before cancel: %v", err)
	}
	cancel()
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("after cancel: %v, want context.Canceled", err)
	}
	if n, err := r.Read(nil); n != 0 || err == nil {
		// ctx ended: even an empty read reports it.
		t.Fatalf("empty read after cancel: %d %v", n, err)
	}
}

func TestEmptyReadIsNotAnEOF(t *testing.T) {
	r, undo := withContext(context.Background(), eofReader{})
	defer undo()
	if n, err := r.Read(nil); n != 0 || err != nil {
		t.Fatalf("empty read: %d %v, want 0 nil", n, err)
	}
}
