package odb

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestReadConfigStatFailureNeverOpens: on every platform (wasip1 included,
// where the stat pre-check is the only barrier before a blocking open) a
// failed stat returns its error without calling sys.openPath. A missing
// config still matches fs.ErrNotExist (the caller treats it as "no config");
// a regular file used as a parent directory yields ENOTDIR.
func TestReadConfigStatFailureNeverOpens(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		path string
		want error
	}{
		{"missing", filepath.Join(dir, "config"), fs.ErrNotExist},
		{"file as parent", filepath.Join(file, "config"), syscall.ENOTDIR},
	} {
		t.Run(c.name, func(t *testing.T) {
			opened := 0
			old := sys.openPath
			sys.openPath = func(p string) (*os.File, error) { opened++; return old(p) }
			t.Cleanup(func() { sys.openPath = old })
			_, err := readConfig(c.path)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if opened != 0 {
				t.Fatal("openPath was called after a failed stat")
			}
		})
	}
}
