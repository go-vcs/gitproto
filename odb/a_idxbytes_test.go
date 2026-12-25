package odb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// IdxBytes is what a caller sharing one memory budget charges for a store: the
// size of every pack index held, nothing for loose objects, nothing once the
// store is closed.
func TestIdxBytesIsTheSizeOfTheIndexesHeld(t *testing.T) {
	loose := newRepo(t, 5)
	s := mustOpen(t, objDir(loose), Limits{})
	if got := s.IdxBytes(); got != 0 {
		t.Fatalf("a store of loose objects holds %d bytes of pack index", got)
	}

	packed := newRepo(t, 5)
	git(t, packed, "repack", "-adf")
	idx, err := filepath.Glob(filepath.Join(objDir(packed), "pack", "*.idx"))
	if err != nil || len(idx) != 1 {
		t.Fatalf("want one pack index, got %v (%v)", idx, err)
	}
	fi, err := os.Stat(idx[0])
	if err != nil {
		t.Fatal(err)
	}
	s = mustOpen(t, objDir(packed), Limits{})
	if got := s.IdxBytes(); got != fi.Size() || got == 0 {
		t.Fatalf("IdxBytes = %d, the index file is %d bytes", got, fi.Size())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.IdxBytes(); got != 0 {
		t.Fatalf("a closed store holds %d bytes of pack index", got)
	}
}

// A store whose index would not fit the memory bound is refused when it is
// read, and holds nothing for it.
func TestIdxBytesRefusesWhatWouldNotFit(t *testing.T) {
	packed := newRepo(t, 5)
	git(t, packed, "repack", "-adf")
	s, err := Open(objDir(packed), Limits{MaxIdxTotalBytes: 64, MaxIdxBytes: 64})
	if err == nil {
		s.Close()
		t.Fatal("an index over the bound was accepted")
	}
	if !strings.Contains(err.Error(), "bound is 64") {
		t.Fatalf("the refusal does not name the bound: %v", err)
	}
}
