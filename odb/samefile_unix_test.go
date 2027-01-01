//go:build unix

package odb

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// foreignInfo is a FileInfo whose Sys is not the system's stat.
type foreignInfo struct{ fs.FileInfo }

func (foreignInfo) Sys() any { return nil }

// A probe that cannot compare says no: the store then looks for the object
// elsewhere, where a yes would answer from a pack it knows nothing about.
func TestDirProbeCannotTell(t *testing.T) {
	_, d, _, fi := probeDir(t)
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("same panicked on a FileInfo without a stat: %v", r)
			}
		}()
		if d.same("pack/a.pack", foreignInfo{fi}) {
			t.Error("same = true for a FileInfo without a stat")
		}
	}()
	if !d.same("pack/a.pack", fi) {
		t.Fatal("same = false for the open file")
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	if d.same("pack/a.pack", fi) {
		t.Error("same = true from a closed probe")
	}
}

// A signal during the call is not an answer about the pack.
func TestDirProbeInterrupted(t *testing.T) {
	_, d, _, fi := probeDir(t)
	prev, calls := fstatat, 0
	t.Cleanup(func() { fstatat = prev })
	fstatat = func(fd int, name string, st *unix.Stat_t, flags int) error {
		if calls++; calls < 3 {
			return unix.EINTR
		}
		return prev(fd, name, st, flags)
	}
	if !d.same("pack/a.pack", fi) || calls != 3 {
		t.Fatalf("same = false after %d calls, want true after 3", calls)
	}
}

func TestDirProbeOnAClosedRoot(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if d, err := newDirProbe(root); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("newDirProbe = %v, %v, want %v", d, err, os.ErrClosed)
	}
	if d, err := probeOn(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("probeOn(nil) = %v, %v, want %v", d, err, os.ErrInvalid)
	}
}

// A store that cannot check its packs does not open.
func TestOpenWithoutAProbe(t *testing.T) {
	want := errors.New("no descriptor left")
	prev := openProbe
	t.Cleanup(func() { openProbe = prev })
	openProbe = func(*os.Root) (*dirProbe, error) { return nil, want }
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if s, err := openRoot(context.Background(), root, "objects", Limits{}, nil); !errors.Is(err, want) {
		t.Fatalf("openRoot = %v, %v, want %v", s, err, want)
	}
}
