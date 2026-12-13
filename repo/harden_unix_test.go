//go:build unix

package repo

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// swapForFIFO replaces the directory p by a FIFO.
func swapForFIFO(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFIFOSwapAtOpen swaps a directory for a FIFO after it was looked at and
// before it is opened: the open is a directory open, so it is refused at once
// and never waits for a writer.
func TestFIFOSwapAtOpen(t *testing.T) {
	t.Run("git dir, no confine", func(t *testing.T) {
		d := minimal(t)
		base := sys
		defer func() { sys = base }()
		w := sys.openBase
		sys.openBase = func(p string) (*os.Root, error) {
			swapForFIFO(t, d)
			return w(p)
		}
		if err := openIn(t, d, Options{}); err == nil {
			t.Fatal("opened a FIFO as a directory")
		}
	})
	t.Run("git dir, confine", func(t *testing.T) {
		d := minimal(t)
		base := sys
		defer func() { sys = base }()
		w := sys.openRoot
		sys.openRoot = func(r *os.Root, p string) (*os.Root, error) {
			swapForFIFO(t, d)
			return w(r, p)
		}
		if err := openIn(t, d, Options{Confine: filepath.Dir(d)}); err == nil {
			t.Fatal("opened a FIFO as a directory")
		}
	})
	t.Run("objects", func(t *testing.T) {
		d := minimal(t)
		base := sys
		defer func() { sys = base }()
		w := sys.openRoot
		sys.openRoot = func(r *os.Root, p string) (*os.Root, error) {
			if p == dotted("objects") {
				swapForFIFO(t, filepath.Join(d, "objects"))
			}
			return w(r, p)
		}
		if err := openIn(t, d, Options{}); err == nil {
			t.Fatal("opened a FIFO as objects")
		}
	})
}

// TestAbsoluteSymlinks: an absolute symlink inside the repository is followed
// to where it leads, so a gitfile or a commondir naming an absolute directory
// through a symlinked parent opens like git does.
func TestAbsoluteSymlinks(t *testing.T) {
	d := tree(t)
	real1 := filepath.Join(d, "real")
	r := filepath.Join(real1, "r.git")
	write(t, filepath.Join(r, "HEAD"), "ref: refs/heads/main\n")
	mkdirs(t, filepath.Join(r, "refs"), filepath.Join(r, "objects"))
	link := filepath.Join(d, "link")
	if err := os.Symlink(real1, link); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(d, "wt")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(link, "r.git")+"\n")
	rp, err := Open(filepath.Join(wt, ".git"), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rp.Close()
	if rp.GitDir != r {
		t.Errorf("GitDir %q, want %q", rp.GitDir, r)
	}
	if rp.WorkTree != "" && rp.WorkTree != wt {
		t.Errorf("WorkTree %q", rp.WorkTree)
	}
}

// TestAbsoluteSymlinkOutOfConfine: the same link, with Confine, may not lead
// out.
func TestAbsoluteSymlinkOutOfConfine(t *testing.T) {
	d := tree(t)
	out := filepath.Join(d, "out", "r.git")
	write(t, filepath.Join(out, "HEAD"), "ref: refs/heads/main\n")
	mkdirs(t, filepath.Join(out, "refs"), filepath.Join(out, "objects"))
	in := filepath.Join(d, "in")
	mkdirs(t, in)
	if err := os.Symlink(filepath.Join(d, "out"), filepath.Join(in, "l")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(in, ".git"), "gitdir: "+filepath.Join(in, "l", "r.git")+"\n")
	_, err := Open(filepath.Join(in, ".git"), Options{SkipOwnership: true, Confine: in})
	if !errors.Is(err, ErrConfined) {
		t.Fatalf("got %v", err)
	}
}

// TestObjectsSymlinkOutOfCommonDir: objects is opened once from the common
// root, so a symlink leaving it is refused rather than followed.
func TestObjectsSymlinkOutOfCommonDir(t *testing.T) {
	d := minimal(t)
	other := filepath.Join(tree(t), "o")
	mkdirs(t, other)
	if err := os.Remove(filepath.Join(d, "objects")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(d, "objects")); err != nil {
		t.Fatal(err)
	}
	if err := openIn(t, d, Options{}); !errors.Is(err, ErrConfined) {
		t.Fatalf("got %v", err)
	}
}

// TestHEADSymlinkToUnbornBranch: git accepts a HEAD that is a symlink to a
// ref that does not exist yet.
func TestHEADSymlinkToUnbornBranch(t *testing.T) {
	d := minimal(t)
	if err := os.Remove(filepath.Join(d, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("refs/heads/unborn", filepath.Join(d, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := openIn(t, d, Options{}); err != nil {
		t.Fatalf("got %v", err)
	}
	// ...but a symlink leading outside refs/ is not a HEAD.
	if err := os.Remove(filepath.Join(d, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(d, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := openIn(t, d, Options{}); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("got %v", err)
	}
}

// TestTenantHop: a gitfile inside one tenant naming a sibling tenant is
// refused by a per-tenant Confine, and is not followed at all under NoHops.
func TestTenantHop(t *testing.T) {
	d := tree(t)
	a, b := filepath.Join(d, "a"), filepath.Join(d, "b")
	for _, x := range []string{a, b} {
		write(t, filepath.Join(x, "r.git", "HEAD"), "ref: refs/heads/main\n")
		mkdirs(t, filepath.Join(x, "r.git", "refs"), filepath.Join(x, "r.git", "objects"))
	}
	write(t, filepath.Join(a, "wt", ".git"), "gitdir: "+filepath.Join(b, "r.git")+"\n")
	g := filepath.Join(a, "wt", ".git")
	if _, err := Open(g, Options{SkipOwnership: true, Confine: a}); !errors.Is(err, ErrConfined) {
		t.Errorf("confined to the tenant: %v", err)
	}
	if _, err := Open(g, Options{SkipOwnership: true, NoHops: true}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("NoHops: %v", err)
	}
	// A commondir is a hop too.
	w := filepath.Join(a, "r.git")
	write(t, filepath.Join(w, "commondir"), filepath.Join(b, "r.git")+"\n")
	if _, err := Open(w, Options{SkipOwnership: true, NoHops: true}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("NoHops commondir: %v", err)
	}
	if _, err := Open(w, Options{SkipOwnership: true, Confine: a}); !errors.Is(err, ErrConfined) {
		t.Errorf("confined commondir: %v", err)
	}
}
