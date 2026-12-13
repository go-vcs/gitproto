//go:build unix

package repo

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// A last component that is not a directory (regular file, FIFO) ends the walk
// with a refusal, never with an unrecorded name that is later opened by path.
func TestNoHopsWalkRefusesNonDirectory(t *testing.T) {
	root := twoTenants(t)
	write(t, filepath.Join(root, "a", "file"), "x")
	if err := unix.Mkfifo(filepath.Join(root, "a", "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "fifo"} {
		if _, _, err := walkDirs(nil, root, []string{"a", name}, nil); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s as last component: %v", name, err)
		}
		if _, _, err := walkDirs(nil, root, []string{"a", name, "x"}, nil); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s as middle component: %v", name, err)
		}
	}
}

// The git dir is a file or a FIFO at the moment of the walk and is swapped for
// a symlink to the sibling tenant before the by-name open: the sibling's
// repository must never be opened, confined or not.
func TestNoHopsLastComponentNotDirectory(t *testing.T) {
	for _, kind := range []string{"file", "fifo"} {
		for _, confine := range []bool{true, false} {
			name := kind + "/confine=" + strconv.FormatBool(confine)
			t.Run(name, func(t *testing.T) {
				root := twoTenants(t)
				gd := filepath.Join(root, "a", "r.git")
				opts := Options{SkipOwnership: true, NoHops: true}
				if confine {
					opts.Confine = root
				}
				defer func(f func(string)) { sys.hop = f }(sys.hop)
				defer func(f func(*os.Root, string) (*os.Root, error)) { sys.openRoot = f }(sys.openRoot)
				hopped, linked := false, false
				sys.hop = func(p string) {
					if p != gd || hopped {
						return
					}
					hopped = true
					if err := os.Rename(gd, gd+".orig"); err != nil {
						t.Error(err)
						return
					}
					if kind == "fifo" {
						if err := unix.Mkfifo(gd, 0o600); err != nil {
							t.Error(err)
						}
					} else {
						write(t, gd, "x")
					}
				}
				real := sys.openRoot
				sys.openRoot = func(b *os.Root, n string) (*os.Root, error) {
					if hopped && !linked {
						linked = true
						if err := os.Remove(gd); err != nil {
							t.Error(err)
						} else if err := os.Symlink(filepath.Join("..", "..", "b", "r.git"), gd); err != nil {
							t.Error(err)
						}
					}
					return real(b, n)
				}
				r, err := Open(gd, opts)
				if err == nil {
					r.Close()
					t.Fatal("a non-directory git dir was opened")
				}
				if !hopped {
					t.Fatal("the hook never ran")
				}
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("got %v, want ErrUnsupported", err)
				}
			})
		}
	}
}
