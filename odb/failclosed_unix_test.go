//go:build unix

package odb

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestReadConfigStatErrorFailsClosed: a missing config still matches
// fs.ErrNotExist (the caller treats it as "no config"); an unreadable parent
// returns its permission error rather than going on to open.
func TestReadConfigStatErrorFailsClosed(t *testing.T) {
	dir := t.TempDir()
	opened := 0
	old := sys.openPath
	sys.openPath = func(p string) (*os.File, error) { opened++; return old(p) }
	t.Cleanup(func() { sys.openPath = old })
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	parent := filepath.Join(dir, "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(parent, "config")
	if err := os.WriteFile(p, []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o700) })
	if _, err := readConfig(p); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unreadable parent: err = %v, want fs.ErrPermission", err)
	}
	if opened != 0 {
		t.Fatal("unreadable parent: openPath was called after a failed stat")
	}
}
