package packfile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// splitSource serves the pack but its trailer, then cancels the context when
// the trailer is asked for: nothing between that point and the end of the
// resolve phase looks at the context except the checks under test.
type splitSource struct {
	head, tail []byte
	cancel     func()
}

func (s *splitSource) Read(p []byte) (int, error) {
	if len(s.head) > 0 {
		n := copy(p, s.head)
		s.head = s.head[n:]
		return n, nil
	}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if len(s.tail) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.tail)
	s.tail = s.tail[n:]
	return n, nil
}

func indexCancelledAtTrailer(t *testing.T, pack []byte, st Store) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cut := len(pack) - 20
	src := &splitSource{head: pack[:cut], tail: pack[cut:], cancel: cancel}
	var err error
	dir := t.TempDir()
	within(t, 20*time.Second, func() { _, err = Index(ctx, src, dir, st, Limits{}) })
	return err
}

// The context is looked at while deltas are resolved against their in-pack
// base, and while the thin bases are fetched from the store.
func TestResolveStopsWhenCancelled(t *testing.T) {
	base := bytes.Repeat([]byte("0123456789abcdef"), 8)
	inPack := buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), append(append([]byte(nil), base...), "x"...))},
	)
	if err := indexCancelledAtTrailer(t, inPack, mapStore{}); !errors.Is(err, context.Canceled) {
		t.Errorf("in-pack delta: %v", err)
	}
	st := mapStore{}
	tb := []byte("a base only the store has, long enough to be worth a delta")
	id := st.add(Blob, tb)
	thin := buildPack(pobj{typ: typeRefDelta, ref: id, data: insertDelta(len(tb), append(append([]byte(nil), tb...), "!"...))})
	cs := &countStore{Store: st}
	if err := indexCancelledAtTrailer(t, thin, cs); !errors.Is(err, context.Canceled) {
		t.Errorf("thin base: %v", err)
	}
	if cs.reads != 0 {
		t.Errorf("the store was read %d times after the context was cancelled", cs.reads)
	}
}

type countStore struct {
	Store
	reads int
}

func (c *countStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	c.reads++
	return c.Store.Read(ctx, id, max)
}

func refused(t *testing.T, pack []byte, st Store, lim Limits, want error) {
	t.Helper()
	var err error
	dir := t.TempDir()
	within(t, 20*time.Second, func() { _, err = Index(context.Background(), bytes.NewReader(pack), dir, st, lim) })
	if !errors.Is(err, want) {
		t.Errorf("got %v, want %v", err, want)
	}
}

// What a delta builds is held to the rules of its type: a delta cannot smuggle
// in a tree the pack would have been refused for, nor an object twice.
func TestDeltaResultsAreChecked(t *testing.T) {
	zero := make([]byte, 20)
	tree := append([]byte("100644 f\x00"), zero...)
	refused(t, buildPack(
		pobj{typ: 2, data: tree},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(tree), []byte("not a tree"))},
	), mapStore{}, Limits{}, ErrCorrupt)

	base := bytes.Repeat([]byte("0123456789abcdef"), 8)
	same := append(append([]byte(nil), base...), "same"...)
	refused(t, buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), same)},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), same)},
	), mapStore{}, Limits{}, ErrCorrupt)
	// A delta that rebuilds its own base is a duplicate too.
	refused(t, buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), base)},
	), mapStore{}, Limits{}, ErrCorrupt)
}

// The result of a delta is counted against the live memory bound on its own,
// not only the base and the payload.
func TestDeltaResultCountsAsLive(t *testing.T) {
	base := bytes.Repeat([]byte("a"), 1000)
	res := bytes.Repeat([]byte("b"), 2000)
	pack := buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), res)},
	)
	// base 1000 + payload ~2000 fit; the result's 2000 on top does not.
	refused(t, pack, mapStore{}, Limits{MaxLiveBytes: 4000}, ErrLimit)
	if _, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), mapStore{}, Limits{MaxLiveBytes: 1 << 20}); err != nil {
		t.Fatalf("the same pack with room: %v", err)
	}
}

// A thin base read from the store counts against the total.
func TestThinBaseCountsAsTotal(t *testing.T) {
	st := mapStore{}
	tb := bytes.Repeat([]byte("t"), 60)
	id := st.add(Blob, tb)
	res := append(append([]byte(nil), tb...), "0123456789"...)
	pack := buildPack(pobj{typ: typeRefDelta, ref: id, data: insertDelta(len(tb), res)})
	// The result (70) fits in 100; the base (60) on top of it does not.
	refused(t, pack, st, Limits{MaxTotalBytes: 100}, ErrLimit)
	if _, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{MaxTotalBytes: 1000}); err != nil {
		t.Fatalf("the same pack with room: %v", err)
	}
}
