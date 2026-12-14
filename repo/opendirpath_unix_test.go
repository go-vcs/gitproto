//go:build unix

package repo

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestOpenDirPathStatsFirst: a FIFO or a regular file where a directory is
// expected is refused by openDirPath's stat (errPathNotDir), not by the open of
// "name/." (ENOTDIR on unix, a wait for a writer on wasip1). A directory
// opens; a missing path returns the stat's error.
func TestOpenDirPathStatsFirst(t *testing.T) {
	d := t.TempDir()
	fifo := filepath.Join(d, "fifo")
	if err := mkfifo(fifo); err != nil {
		t.Fatal(err)
	}
	reg := filepath.Join(d, "reg")
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fifo, reg} {
		r, err := openDirPath(p)
		if r != nil {
			r.Close()
		}
		if !errors.Is(err, errPathNotDir) {
			t.Errorf("openDirPath(%s) = %v, want errPathNotDir from the stat", filepath.Base(p), err)
		}
	}
	r, err := openDirPath(d)
	if err != nil {
		t.Fatalf("openDirPath(dir) = %v", err)
	}
	r.Close()
	if _, err := openDirPath(filepath.Join(d, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("openDirPath(missing) = %v, want ErrNotExist", err)
	}
}
