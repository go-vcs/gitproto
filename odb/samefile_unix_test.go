//go:build unix

package odb

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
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
}

// A probe that gets no connection fails, and closes the directory it opened.
func TestDirProbeWithoutAConnection(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	want := errors.New("no connection")
	var opened *os.File
	prev := rawConn
	t.Cleanup(func() { rawConn = prev })
	rawConn = func(f *os.File) (syscall.RawConn, error) {
		opened = f
		return nil, want
	}
	if d, err := newDirProbe(root); !errors.Is(err, want) {
		t.Fatalf("newDirProbe = %v, %v, want %v", d, err, want)
	}
	if err := opened.Close(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("the directory was left open: Close = %v", err)
	}
}

// The kernel follows a pack directory that has become a symlink out of the
// objects directory: the answer is still about the file, not about the way to it.
func TestDirProbeThroughALinkOutside(t *testing.T) {
	dir, d, _, fi := probeDir(t)
	pack, out := filepath.Join(dir, "pack"), filepath.Join(t.TempDir(), "pack")
	must(t, os.Rename(pack, out))
	must(t, os.Symlink(out, pack))
	if !d.same("pack/a.pack", fi) {
		t.Error("same = false for the open file behind the link")
	}
	file := filepath.Join(out, "a.pack")
	must(t, os.WriteFile(file+".new", []byte("a"), 0o644))
	must(t, os.Rename(file+".new", file))
	if d.same("pack/a.pack", fi) {
		t.Error("same = true for a copy behind the link")
	}
}

// Close gives back the probe's descriptor.
func TestCloseClosesTheProbe(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	s, err := openRoot(context.Background(), root, "objects", Limits{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.probe.f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("the probe was left open: Stat = %v, want %v", err, os.ErrClosed)
	}
}

// A store that cannot check its packs does not open, and closes its root.
func TestOpenWithoutAProbe(t *testing.T) {
	want := errors.New("no descriptor left")
	prev := openProbe
	t.Cleanup(func() { openProbe = prev })
	var held *os.Root
	openProbe = func(r *os.Root) (*dirProbe, error) { held = r; return nil, want }
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if s, err := openRoot(context.Background(), root, "objects", Limits{}, nil); !errors.Is(err, want) {
		t.Fatalf("openRoot = %v, %v, want %v", s, err, want)
	}
	if f, err := held.Open("."); !errors.Is(err, os.ErrClosed) {
		t.Errorf("the root was left open: Open = %v, %v, want %v", f, err, os.ErrClosed)
	}
}
