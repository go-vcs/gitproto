package odb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// countListings counts the listings of objects/pack from here on.
func countListings(t *testing.T) *int {
	t.Helper()
	n := 0
	prev := listed
	listed = func() { n++ }
	t.Cleanup(func() { listed = prev })
	return &n
}

// missLimited looks up five absent objects; each must get the limit error,
// never "absent".
func missLimited(t *testing.T, s *Store, what, msg string) {
	t.Helper()
	for i := 0; i < 5; i++ {
		_, _, err := s.Read(context.Background(), packfile.ID{0xd1, byte(i)}, 10)
		wantMsg(t, what, err, packfile.ErrLimit, msg)
	}
}

// idxBytesOf is what the index of p holds in memory.
func idxBytesOf(t *testing.T, p *pb) int64 {
	t.Helper()
	dir := newObjects(t)
	p.install(t, dir)
	return mustOpen(t, dir, Limits{}).idxTotal
}

func TestMaxPacksKeepsSettledDirectorySkip(t *testing.T) {
	dir := newObjects(t)
	a, _ := blobPack("first")
	a.install(t, dir)
	s := mustOpen(t, dir, Limits{MaxPacks: 1})
	held := packFiles(t, dir)
	b, id := blobPack("second")
	b.install(t, dir)
	settle(t, dir)
	lists := countListings(t)
	missLimited(t, s, "more packs than MaxPacks", "more than 1 packs")
	if *lists != 1 {
		t.Errorf("a settled directory over MaxPacks was listed %d times, want 1", *lists)
	}
	// Room is made: the directory changes, and the refused pack is loaded.
	for _, f := range held {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "second" {
		t.Errorf("after a pack was removed: %q %v", d, err)
	}
}

func TestMaxIdxTotalKeepsSettledDirectorySkip(t *testing.T) {
	a, _ := blobPack("first")
	one := idxBytesOf(t, a)
	dir := newObjects(t)
	a.install(t, dir)
	s := mustOpen(t, dir, Limits{MaxIdxTotalBytes: one + one/2})
	held := packFiles(t, dir)
	b, id := blobPack("second")
	b.install(t, dir)
	settle(t, dir)
	lists := countListings(t)
	missLimited(t, s, "indexes over MaxIdxTotalBytes", "pack indexes would hold more than")
	if *lists != 1 {
		t.Errorf("a settled directory over MaxIdxTotalBytes was listed %d times, want 1", *lists)
	}
	for _, f := range held {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "second" {
		t.Errorf("after a pack was removed: %q %v", d, err)
	}
}

// The reverse indexes are charged to the same budget, and a failed one gives
// its charge back while the directory stands still: a pack refused for that
// room must be loaded by the next miss.
func TestRoomGivenBackBringsTheListingBack(t *testing.T) {
	a, _ := blobPack("first")
	one := idxBytesOf(t, a)
	dir := newObjects(t)
	a.install(t, dir)
	s := mustOpen(t, dir, Limits{MaxIdxTotalBytes: 2 * one})
	p := (*s.packs.Load())[0]
	turn, err := s.takeRevTurn(p)
	if err != nil || turn.charged == 0 {
		t.Fatalf("turn: %+v %v", turn, err)
	}
	b, id := blobPack("second")
	b.install(t, dir)
	settle(t, dir)
	lists := countListings(t)
	missLimited(t, s, "no room beside a reverse index", "pack indexes would hold more than")
	if *lists != 1 {
		t.Errorf("listed %d times while nothing changed, want 1", *lists)
	}
	s.endRevTurn(p, turn, nil)
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "second" {
		t.Errorf("after the room was given back: %q %v", d, err)
	}
	if *lists != 2 {
		t.Errorf("listed %d times in all, want 2", *lists)
	}
}

func TestListingBoundKeepsSettledDirectorySkip(t *testing.T) {
	// A bad pair is remembered first, then deleted: it must not keep the
	// directory from settling either.
	s, bad, lists := settledWithBadPack(t)
	dir := filepath.Dir(filepath.Dir(bad))
	for _, f := range []string{bad + ".pack", bad + ".idx"} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	old := maxPackDirEntries
	maxPackDirEntries = 3
	t.Cleanup(func() { maxPackDirEntries = old })
	junk := func(i int) string { return filepath.Join(dir, "pack", "junk"+itoa(i)) }
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(junk(i), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	settle(t, dir)
	*lists = 0
	missLimited(t, s, "too many entries", "more than 3 entries")
	if *lists != 1 {
		t.Errorf("a settled directory with too many entries was listed %d times, want 1", *lists)
	}
	if err := os.Remove(junk(0)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{0xd2}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("after an entry was removed: %v, want ErrNotFound", err)
	}
}
