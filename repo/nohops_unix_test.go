//go:build unix

package repo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// twoTenants builds root/a/r.git (HEAD main) and root/b/r.git (HEAD sibling).
func twoTenants(t *testing.T) string {
	t.Helper()
	root := filepath.Join(tree(t), "tenants")
	bareDirs(t, filepath.Join(root, "a", "r.git"))
	bareDirs(t, filepath.Join(root, "b", "r.git"))
	write(t, filepath.Join(root, "b", "r.git", "HEAD"), "ref: refs/heads/sibling\n")
	return root
}

func swapForLink(t *testing.T, dir, target string) {
	t.Helper()
	if err := os.Rename(dir, dir+".orig"); err != nil {
		t.Error(err)
		return
	}
	// A relative link: os.Root refuses an absolute one, which would hide the
	// flaw this test is about (a link that stays inside the Confine).
	rel, err := filepath.Rel(filepath.Dir(dir), target)
	if err != nil {
		t.Error(err)
		return
	}
	if err := os.Symlink(rel, dir); err != nil {
		t.Error(err)
	}
}

// A directory swapped for a symlink to the sibling tenant BETWEEN the steps of
// the walk must be refused: the symlink stays inside the shared Confine, so
// os.Root alone would follow it. The check is on the handle at the moment of
// the open (openat with O_NOFOLLOW), not on the path text beforehand.
func TestNoHopsSwapBetweenWalkSteps(t *testing.T) {
	for _, swap := range []string{"a", "a/r.git"} {
		t.Run(swap, func(t *testing.T) {
			root := twoTenants(t)
			defer func(f func(string)) { sys.hop = f }(sys.hop)
			done := false
			sys.hop = func(p string) {
				if !done && p == filepath.Join(root, swap) {
					done = true
					target := filepath.Join(root, "b")
					if swap == "a/r.git" {
						target = filepath.Join(root, "b", "r.git")
					}
					swapForLink(t, p, target)
				}
			}
			r, err := Open(filepath.Join(root, "a", "r.git"), Options{SkipOwnership: true, Confine: root, NoHops: true})
			if err == nil {
				r.Close()
			}
			if !done {
				t.Fatal("the hook never ran")
			}
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("got %v, want ErrUnsupported", err)
			}
			if !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("refused for another reason than the symlink: %v", err)
			}
		})
	}
}

// The swap can also come after the walk, before a directory is opened by name:
// what is opened must be the directory the walk reached.
func TestNoHopsSwapAfterWalk(t *testing.T) {
	root := twoTenants(t)
	defer func(f func(*os.Root, string) (*os.Root, error)) { sys.openRoot = f }(sys.openRoot)
	real := sys.openRoot
	done := false
	sys.openRoot = func(b *os.Root, name string) (*os.Root, error) {
		if !done && strings.HasPrefix(name, "a") {
			done = true
			swapForLink(t, filepath.Join(root, "a"), filepath.Join(root, "b"))
		}
		return real(b, name)
	}
	r, err := Open(filepath.Join(root, "a", "r.git"), Options{SkipOwnership: true, Confine: root, NoHops: true})
	if err == nil {
		r.Close()
	}
	if !done {
		t.Fatal("the hook never ran")
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v, want ErrUnsupported", err)
	}
}

// Bounded race: one goroutine flips root/t between tenant A's directory and a
// symlink to the sibling tenant while another opens root/t/r.git under NoHops.
// A success may only ever show A's HEAD.
func TestNoHopsRaceNeverReachesSibling(t *testing.T) {
	root := twoTenants(t)
	tdir := filepath.Join(root, "t")
	if err := os.Rename(filepath.Join(root, "a"), tdir); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			os.Rename(tdir, tdir+".real")
			os.Symlink(filepath.Join(root, "b"), tdir)
			os.Remove(tdir)
			os.Rename(tdir+".real", tdir)
		}
	}()
	var escapes, opens int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := Open(filepath.Join(tdir, "r.git"), Options{SkipOwnership: true, Confine: root, NoHops: true})
		if err != nil {
			continue
		}
		opens++
		b, rerr := readSmall(r.gitRoot, "HEAD", "HEAD", 1024)
		if rerr == nil && strings.Contains(string(b), "sibling") {
			escapes++
		}
		r.Close()
	}
	stop.Store(true)
	wg.Wait()
	if escapes != 0 {
		t.Fatalf("%d of %d opens reached the sibling tenant", escapes, opens)
	}
	t.Logf("%d opens, 0 escapes", opens)
}
