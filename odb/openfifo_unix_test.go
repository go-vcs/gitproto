//go:build unix

package odb

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A directory swapped for a FIFO between Open's Stat and its open must not hang
// the call: the open names the last component as a directory ("/."), so a FIFO
// there is refused at once instead of waiting for a writer.
func TestOpenFIFOSwappedAfterStat(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "objects")
	if err := os.MkdirAll(filepath.Join(dir, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sys.statPath
	defer func() { sys.statPath = old }()
	sys.statPath = func(p string) (fs.FileInfo, error) {
		fi, err := os.Stat(p)
		if err == nil {
			// The directory the Stat saw is replaced by a FIFO.
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(p, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return fi, err
	}
	res := make(chan error, 1)
	go func() {
		s, err := Open(dir, Limits{})
		if err == nil {
			s.Close()
		}
		res <- err
	}()
	select {
	case err := <-res:
		if err == nil {
			t.Fatal("a FIFO opened as the objects directory")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Open hung on a directory swapped for a FIFO")
	}
}
