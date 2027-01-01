package odb

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// failingCtx reports no error for its first n calls of Err, then Canceled: it
// stops a scan at an exact step without a clock.
type failingCtx struct {
	context.Context
	left atomic.Int64
}

func (c *failingCtx) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}
func (c *failingCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *failingCtx) Done() <-chan struct{}       { return nil }

// OpenContext stops loading the pack indexes when its context ends, and the
// store is not returned (N1: the open reads every idx, and ran outside any bound).
func TestOpenContextStopsTheLoad(t *testing.T) {
	dir := newObjects(t)
	p, _ := blobPack("open context")
	p.install(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s, err := OpenContext(ctx, dir, Limits{}); !errors.Is(err, context.Canceled) || s != nil {
		t.Fatalf("OpenContext on a done context: %v, %v", s, err)
	}
	s, err := OpenContext(context.Background(), dir, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := len(s.packs.Load().list); n != 1 {
		t.Fatalf("%d packs", n)
	}
}

// A scan that its context stopped, at any step, publishes the packs it has
// loaded, keeps no directory signature, and is not shared with the callers that
// come after it: they scan for themselves.
func TestStoppedScanLeavesAConsistentStore(t *testing.T) {
	for n := range 8 {
		dir := newObjects(t)
		s := mustOpen(t, dir, Limits{})
		pa, _ := blobPack("stopped scan a")
		pb2, _ := blobPack("stopped scan b")
		pa.install(t, dir)
		pb2.install(t, dir)
		ctx := &failingCtx{Context: context.Background()}
		ctx.left.Store(int64(n))
		err := s.rescan(ctx, forceScan)
		s.mu.Lock()
		held, listed := len(s.known), len(s.packs.Load().list)
		s.mu.Unlock()
		if held != listed {
			t.Fatalf("n=%d: %d packs known, %d published (err %v)", n, held, listed, err)
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("n=%d: %v", n, err)
		}
		if err != nil && s.sig.fi != nil {
			t.Errorf("n=%d: a stopped scan kept a signature", n)
		}
		// A caller that would share that scan's result scans instead.
		if err := s.rescan(context.Background(), s.started.Load()-1); err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if got := len(s.packs.Load().list); got != 2 {
			t.Fatalf("n=%d: %d packs after the full scan, want 2", n, got)
		}
		s.Close()
	}
}
