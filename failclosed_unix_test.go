//go:build unix

package gitproto

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestOpenRegularStatErrorFailsClosed: a missing path still yields an error
// matching fs.ErrNotExist (lazyconfig treats that as "no file"), and an
// unreadable parent yields its permission error, never an open.
func TestOpenRegularStatErrorFailsClosed(t *testing.T) {
	dir := t.TempDir()
	opened := 0
	old := openFn
	openFn = func(p string) (*os.File, error) { opened++; return old(p) }
	t.Cleanup(func() { openFn = old })

	_, err := openRegular(filepath.Join(dir, "missing"), 10)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: err = %v, want fs.ErrNotExist", err)
	}
	if opened != 0 {
		t.Fatal("missing: openFn was called after a failed stat")
	}

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	parent := filepath.Join(dir, "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(parent, "f")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o700) })
	_, err = openRegular(p, 10)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unreadable parent: err = %v, want fs.ErrPermission", err)
	}
	if opened != 0 {
		t.Fatal("unreadable parent: openFn was called after a failed stat")
	}
}
