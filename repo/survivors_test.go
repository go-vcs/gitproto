//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func TestDotted(t *testing.T) {
	for in, want := range map[string]string{".": ".", "": ".", "a": "a/.", "a/b": "a/b/."} {
		if got := dotted(in); got != want {
			t.Errorf("dotted(%q) = %q, want %q", in, got, want)
		}
	}
}

func rootOf(t *testing.T, d string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestHeadBytesKinds(t *testing.T) {
	d := tree(t)
	root := rootOf(t, d)
	if _, err := headBytes(root, "HEAD", 100); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRepository) {
		t.Errorf("missing HEAD: %v", err)
	}
	if err := os.Symlink("refs/heads/unborn", filepath.Join(d, "HEAD")); err != nil {
		t.Fatal(err)
	}
	const target = "refs/heads/unborn"
	if b, err := headBytes(root, "HEAD", int64(len(target))); err != nil || string(b) != "ref: "+target {
		t.Errorf("exact bound: %q %v", b, err)
	}
	if _, err := headBytes(root, "HEAD", int64(len(target))-1); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("over the bound: %v", err)
	}
	base := sys
	defer func() { sys = base }()
	sys.readlink = func(*os.Root, string) (string, error) { return "", errBoom }
	if _, err := headBytes(root, "HEAD", 100); !errors.Is(err, errBoom) {
		t.Errorf("readlink failure: %v", err)
	}
	sys = base
	sys.lstat = func(*os.Root, string) (fs.FileInfo, error) { return nil, errBoom }
	if _, err := headBytes(root, "HEAD", 100); !errors.Is(err, errBoom) || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("lstat failure: %v", err)
	}
}

func TestPhysicalBounds(t *testing.T) {
	d := tree(t)
	c := &opener{o: &Options{}}
	if _, err := c.physical("/" + strings.Repeat("a", maxPathBytes)); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("over: %v", err)
	}
	// At the bound the path is looked at on disk, not refused for its length.
	if _, err := c.physical("/" + strings.Repeat("a", maxPathBytes-1)); errors.Is(err, packfile.ErrLimit) {
		t.Errorf("at the bound: %v", err)
	}
	out := tree(t)
	c = &opener{o: &Options{}, baseDir: d, base: rootOf(t, d)}
	if _, err := c.physical(out); !errors.Is(err, ErrConfined) {
		t.Errorf("outside the confinement: %v", err)
	}
	if _, err := c.dir(out); !errors.Is(err, ErrConfined) {
		t.Errorf("dir outside the confinement: %v", err)
	}
}

func TestOwnedOpenFailure(t *testing.T) {
	d := tree(t)
	root := rootOf(t, d)
	c := &opener{o: &Options{SkipOwnership: true}}
	base := sys
	defer func() { sys = base }()
	sys.open = func(*os.Root, string) (*os.File, error) { return nil, errBoom }
	if err := c.owned(d, root); !errors.Is(err, errBoom) {
		t.Errorf("open failure: %v", err)
	}
	sys = base
	sys.fstat = func(*os.File) (fs.FileInfo, error) { return nil, errBoom }
	if err := c.owned(d, root); !errors.Is(err, errBoom) {
		t.Errorf("fstat failure: %v", err)
	}
}

// A CommonDir that cannot be resolved is refused with its own path and cause.
func TestCommonDirOptionUnresolvable(t *testing.T) {
	d := minimal(t)
	gone := filepath.Join(filepath.Dir(d), "gone")
	_, err := Open(d, Options{SkipOwnership: true, CommonDir: gone})
	var e *Error
	if !errors.As(err, &e) || !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), gone) {
		t.Fatalf("got %v", err)
	}
}
