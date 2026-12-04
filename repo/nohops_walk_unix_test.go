//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// walkDirs and sameWalked refusals that Open's earlier checks hide.
func TestNoHopsWalkRefusals(t *testing.T) {
	root := twoTenants(t)
	// A dot component is refused.
	if _, _, err := walkDirs(nil, "/", []string{".."}, nil); !errors.Is(err, ErrUnsupported) {
		t.Errorf("dot component: %v", err)
	}
	// A start that does not exist, and a start root that is closed.
	if _, _, err := walkDirs(nil, filepath.Join(root, "nope"), nil, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing start: %v", err)
	}
	br, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	br.Close()
	if _, _, err := walkDirs(br, root, nil, nil); !errors.Is(err, os.ErrClosed) {
		t.Errorf("closed start root: %v", err)
	}
	// fstat failing on the start, then on a component.
	defer func(f func(*os.File) (fs.FileInfo, error)) { sys.fstat = f }(sys.fstat)
	for _, failAt := range []int{1, 2} {
		n := 0
		sys.fstat = func(f *os.File) (fs.FileInfo, error) {
			n++
			if n == failAt {
				return nil, errors.New("boom")
			}
			return f.Stat()
		}
		if _, _, err := walkDirs(nil, root, []string{"a"}, nil); err == nil {
			t.Errorf("fstat failure %d accepted", failAt)
		}
	}
	sys.fstat = func(f *os.File) (fs.FileInfo, error) { return f.Stat() }

	// walkNoHops: a path outside the Confine is refused.
	c := &opener{o: &Options{Confine: root, NoHops: true}, baseDir: root}
	if c.base, err = os.OpenRoot(root); err != nil {
		t.Fatal(err)
	}
	defer c.base.Close()
	if err := c.walkNoHops(filepath.Join(filepath.Dir(root), "tenants2", "a")); !errors.Is(err, ErrConfined) {
		t.Errorf("outside: %v", err)
	}
	if err := c.walkNoHops(filepath.Join(root, "a", "r.git")); err != nil {
		t.Fatal(err)
	}
	// sameWalked: an unknown path is refused (fail closed), the right
	// directory passes, another directory is refused, a closed root is an error.
	ra, _ := os.OpenRoot(filepath.Join(root, "a"))
	rb, _ := os.OpenRoot(filepath.Join(root, "b"))
	defer ra.Close()
	defer rb.Close()
	p := filepath.Join(root, "a")
	if err := c.sameWalked(ra, filepath.Join(root, "zzz")); !errors.Is(err, ErrUnsupported) {
		t.Errorf("unknown: %v", err)
	}
	if err := c.sameWalked(ra, p); err != nil {
		t.Errorf("same: %v", err)
	}
	if err := c.sameWalked(rb, p); !errors.Is(err, ErrUnsupported) {
		t.Errorf("other: %v", err)
	}
	rc, _ := os.OpenRoot(filepath.Join(root, "a"))
	rc.Close()
	if err := c.sameWalked(rc, p); err == nil || errors.Is(err, ErrUnsupported) {
		t.Error("closed root accepted")
	}
}
