//go:build linux || darwin || freebsd || netbsd || openbsd

package commitgraph

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO where the graph is expected must be refused, not waited on: Open runs
// under the graph cache's mutex, so a block stalls every pack of the repository.
func TestOpenFIFONeverBlocks(t *testing.T) {
	for _, name := range []string{"commit-graph", filepath.Join("commit-graphs", "commit-graph-chain")} {
		obj := t.TempDir()
		p := filepath.Join(obj, "info", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		type answer struct {
			g   *Graph
			err error
		}
		done := make(chan answer, 1)
		go func() {
			g, err := Open(obj, 1<<20)
			done <- answer{g, err}
		}()
		select {
		case a := <-done:
			if a.err == nil || a.g != nil {
				t.Errorf("%s: a FIFO was accepted: %v, %v", name, a.g, a.err)
			}
		case <-time.After(3 * time.Second):
			// Release the reader so the goroutine ends, then fail.
			w, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				w.Close()
			}
			<-done
			t.Errorf("%s: Open waited for a writer on a FIFO", name)
		}
	}
}
