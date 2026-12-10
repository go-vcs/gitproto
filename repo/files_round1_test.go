package repo

import (
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// The object store is refused whatever the case of its name (a case-insensitive
// file system opens "OBJECTS" as objects).
func TestObjectsGuardIgnoresCase(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "objects", "x"), "x")
	r := openAt(t, d, Options{})
	for _, n := range []string{"objects", "OBJECTS", "Objects/x", "oBjEcTs/info/alternates"} {
		if _, err := r.ReadFile(n, 10); !errors.Is(err, ErrConfined) {
			t.Errorf("ReadFile %q: %v, want ErrConfined", n, err)
		}
		if _, err := r.ReadDir(n, 10); !errors.Is(err, ErrConfined) {
			t.Errorf("ReadDir %q: %v, want ErrConfined", n, err)
		}
	}
}

// A negative bound is refused and a huge one is clamped, not wrapped to a
// negative max+1.
func TestReadDirBoundIsSane(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "refs", "heads", "a"), "x")
	write(t, filepath.Join(d, "refs", "heads", "b"), "x")
	r := openAt(t, d, Options{})
	if _, err := r.ReadDir("refs/heads", -1); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("negative: %v", err)
	}
	if ents, err := r.ReadDir("refs/heads", math.MaxInt); err != nil || len(ents) != 2 {
		t.Errorf("MaxInt: %v %v", ents, err)
	}
}

// A FILE named like a per-worktree directory is a shared ref: read from the
// common directory; the directory of that name is the worktree's.
func TestReadFileOfPerWorktreeDirNameIsShared(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "refs", "worktree"), "x")
	r := openAt(t, d, Options{})
	if b, err := r.ReadFile("refs/worktree", 10); err != nil || string(b) != "x" {
		t.Errorf("%q %v", b, err)
	}
}
