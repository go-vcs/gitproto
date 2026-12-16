package gitproto

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestOpenRegularStatFailureNeverOpens: on every platform (wasip1 included,
// where the stat pre-check is the only barrier before a blocking open) a
// failed stat returns its error without calling openFn. A missing path still
// matches fs.ErrNotExist (lazyconfig treats that as "no file"); a regular
// file used as a parent directory yields ENOTDIR.
func TestOpenRegularStatFailureNeverOpens(t *testing.T) {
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
		{"missing", filepath.Join(dir, "missing"), fs.ErrNotExist},
		{"file as parent", filepath.Join(file, "child"), syscall.ENOTDIR},
	} {
		t.Run(c.name, func(t *testing.T) {
			opened := 0
			old := openFn
			openFn = func(p string) (*os.File, error) { opened++; return old(p) }
			t.Cleanup(func() { openFn = old })
			_, err := openRegular(c.path, 10)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if opened != 0 {
				t.Fatal("openFn was called after a failed stat")
			}
		})
	}
}
