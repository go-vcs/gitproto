//go:build unix

package gitproto

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A FIFO, socket or device under refs/ is no ref: git's loose_fill_ref_dir takes
// regular files, directories and symlinks only. It is skipped, not opened and
// not an error.
func TestFIFORefUnderRefsIsSkipped(t *testing.T) {
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	if err := unix.Mkfifo(filepath.Join(g.Dir, "refs", "heads", "f"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := native(t, NewGitRepo(openRepo(t, g.Dir)))
	if err != nil || len(got) != 2 || got[1].Name != "refs/heads/main" {
		t.Fatalf("%+v %v", got, err)
	}
}

// The git process that lists refs when the files are not read natively ends at
// its deadline: here a reftable directory sends Refs to git, and HEAD, swapped
// for a FIFO after Open, would make git wait for a writer forever.
func TestGitFallbackIsBoundedByItsDeadline(t *testing.T) {
	g := layout(t, nil)
	r := openRepo(t, g.Dir)
	if err := os.Mkdir(filepath.Join(g.Dir, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(g.Dir, "HEAD")
	if err := os.Remove(head); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(head, 0o644); err != nil {
		t.Fatal(err)
	}
	ng := NewGitRepo(r) // the real git: Git is empty
	ng.GitTimeout = 300 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := ng.Refs(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Refs answered on a FIFO HEAD")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Refs still waiting: the git fallback has no deadline")
	}
}

// A ref that vanishes between the listing and the read (packed away) is
// skipped.
func TestLooseFileVanishedIsSkipped(t *testing.T) {
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n", "refs/heads/gone": oidA + "\n"})
	walkHook = func(dir string) {
		if dir == "refs/heads" {
			os.Remove(filepath.Join(g.Dir, "refs", "heads", "gone"))
		}
	}
	defer func() { walkHook = nil }()
	got, err := native(t, g)
	if err != nil || len(got) != 2 || got[1].Name != "refs/heads/main" {
		t.Fatalf("%+v %v", got, err)
	}
}

// A FIFO where a regular file belongs is an error at once, not a wait for a
// writer and not a delegation to git (which would block on it). native has a
// deadline: a read that waits fails the test instead of hanging it. (This is
// the #31 defect: a ref swapped for a FIFO after it was looked at.)
func TestFIFORefIsRefusedNotAwaited(t *testing.T) {
	for _, name := range []string{"HEAD", "packed-refs", "config"} {
		g := layout(t, map[string]string{"packed-refs": ""})
		r := openRepo(t, g.Dir) // opened while the files are regular: the swap comes after
		p := filepath.Join(g.Dir, name)
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		ng := NewGitRepo(r)
		ng.Git = g.Git
		_, err := native(t, ng)
		if err == nil || errors.Is(err, errUnsupported) {
			t.Errorf("%s as a FIFO: %v, want a hard error", name, err)
		}
	}
}
