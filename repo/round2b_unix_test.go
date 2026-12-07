//go:build unix

package repo

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Under NoHops the caller's path may not be, or lie under, a symlink: with a
// Confine shared by tenants, that is how one tenant would reach another.
func TestNoHopsRefusesSymlinkedCallerPath(t *testing.T) {
	d := tree(t)
	root := filepath.Join(d, "tenants")
	bareDirs(t, filepath.Join(root, "a", "r.git"))
	mkdirs(t, filepath.Join(root, "b"))
	if err := os.Symlink(filepath.Join(root, "a", "r.git"), filepath.Join(root, "b", "r.git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "c")); err != nil {
		t.Fatal(err)
	}
	opt := Options{SkipOwnership: true, Confine: root, NoHops: true}

	for _, p := range []string{
		filepath.Join(root, "b", "r.git"), // the repository is a symlink
		filepath.Join(root, "c", "r.git"), // the tenant directory is a symlink
	} {
		r, err := Open(p, opt)
		if err == nil {
			r.Close()
		}
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("Open(%s) = %v, want ErrUnsupported", p, err)
		}
		// Without NoHops it opens (that is the documented difference).
		o2 := opt
		o2.NoHops = false
		r2, err := Open(p, o2)
		if err != nil {
			t.Errorf("Open(%s) without NoHops: %v", p, err)
		} else {
			r2.Close()
		}
	}

	// A plain path opens, and so does one that goes through a symlinked Confine.
	plain := filepath.Join(root, "a", "r.git")
	r, err := Open(plain, opt)
	if err != nil {
		t.Fatalf("plain path: %v", err)
	}
	r.Close()
	cl := filepath.Join(d, "conf-link")
	if err := os.Symlink(root, cl); err != nil {
		t.Fatal(err)
	}
	o3 := Options{SkipOwnership: true, Confine: cl, NoHops: true}
	r, err = Open(filepath.Join(cl, "a", "r.git"), o3)
	if err != nil {
		t.Fatalf("symlinked Confine: %v", err)
	}
	r.Close()
}
