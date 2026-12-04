//go:build unix

package repo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each refusal is checked by its own reason, so that a layer which is
// redundant with a later one cannot be deleted unnoticed.
func TestNoHopsRefusalReasons(t *testing.T) {
	root := twoTenants(t)
	if err := os.Symlink("a", filepath.Join(root, "lnk")); err != nil {
		t.Fatal(err)
	}

	// The walk itself names a symlink.
	if _, _, err := walkDirs(nil, root, []string{"lnk"}, nil); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("walk over a symlink: %v", err)
	}

	// The text check before the walk names the physical path.
	_, err := Open(filepath.Join(root, "lnk", "r.git"), Options{SkipOwnership: true, Confine: root, NoHops: true})
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "symlink (") {
		t.Errorf("text check: %v", err)
	}

	// noSymlinkHop alone.
	c := &opener{o: &Options{NoHops: true}}
	if err := c.noSymlinkHop("/x/y", "/x/z"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("differing physical path: %v", err)
	}
	if err := c.noSymlinkHop("/x/y", "/x/y"); err != nil {
		t.Errorf("same path: %v", err)
	}

	// sameWalked names an unrecorded path, apart from a wrong inode.
	c.walked = nil
	rr, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	if err := c.sameWalked(rr, root); err == nil || !strings.Contains(err.Error(), "not reached by the walk") {
		t.Errorf("unrecorded: %v", err)
	}
}
