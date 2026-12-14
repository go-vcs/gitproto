//go:build wasip1

package repo

import (
	"errors"
	"os"
	"testing"
	"time"
)

// TestOpenDirPathHostFIFO: on wasip1 os.OpenRoot("fifo/.") waits for a writer,
// so openDirPath must refuse a host-made FIFO by its stat, before the open. CI
// makes the FIFO on the host and passes its path in GITPROTO_WASI_FIFO.
func TestOpenDirPathHostFIFO(t *testing.T) {
	fifo := os.Getenv("GITPROTO_WASI_FIFO")
	if fifo == "" {
		t.Skip("GITPROTO_WASI_FIFO not set: no host-made FIFO to test")
	}
	done := make(chan error, 1)
	go func() {
		r, err := openDirPath(fifo)
		if r != nil {
			r.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errPathNotDir) {
			t.Fatalf("openDirPath(host FIFO) = %v, want errPathNotDir", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("openDirPath blocked on a host FIFO")
	}
}
