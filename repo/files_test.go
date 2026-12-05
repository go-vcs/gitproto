package repo

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func openAt(t *testing.T, d string, o Options) *Repository {
	t.Helper()
	o.SkipOwnership = true
	r, err := Open(d, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestReadFileRefusals(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "big"), strings.Repeat("a", 11))
	write(t, filepath.Join(d, "objects", "x"), "x")
	r := openAt(t, d, Options{})
	if b, err := r.ReadFile("big", 11); err != nil || len(b) != 11 {
		t.Errorf("at the bound: %d %v", len(b), err)
	}
	if _, err := r.ReadFile("big", 10); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("over the bound: %v", err)
	}
	if _, err := r.ReadFile("refs", 10); !errors.Is(err, ErrNotRepository) {
		t.Errorf("a directory: %v", err)
	}
	for _, n := range []string{"", "..", "../x", "refs/../HEAD", "refs//x", "refs/./x", "a\x00b", "objects", "objects/x"} {
		_, err := r.ReadFile(n, 10)
		if n == "" { // the repository directory itself: a directory, not a file
			if !errors.Is(err, ErrNotRepository) {
				t.Errorf("%q: %v", n, err)
			}
			continue
		}
		if !errors.Is(err, ErrConfined) {
			t.Errorf("%q: %v, want ErrConfined", n, err)
		}
	}
}

func TestReadDirAndLstat(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "refs", "heads", "a"), "x")
	write(t, filepath.Join(d, "refs", "heads", "b"), "x")
	r := openAt(t, d, Options{})
	ents, err := r.ReadDir("refs/heads", 2)
	if err != nil || len(ents) != 2 {
		t.Fatalf("%v %v", ents, err)
	}
	if _, err := r.ReadDir("refs/heads", 1); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("over the bound: %v", err)
	}
	if _, err := r.ReadDir("refs/none", 5); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	if _, err := r.ReadDir("HEAD", 5); err == nil {
		t.Error("a file listed as a directory")
	}
	if fi, err := r.Lstat("HEAD"); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("Lstat HEAD: %v %v", fi, err)
	}
	if _, err := r.Lstat("reftable"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat missing: %v", err)
	}
	if _, err := r.Lstat("../x"); !errors.Is(err, ErrConfined) {
		t.Errorf("Lstat ..: %v", err)
	}
}

func TestFilesOnAClosedRepository(t *testing.T) {
	d := minimal(t)
	r, err := Open(d, Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := r.ReadFile("HEAD", 10); err == nil {
		t.Error("ReadFile after Close")
	}
	if _, err := r.ReadDir("refs", 10); err == nil {
		t.Error("ReadDir after Close")
	}
	if _, err := r.Lstat("HEAD"); err == nil {
		t.Error("Lstat after Close")
	}
}
