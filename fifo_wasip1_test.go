//go:build wasip1

package gitproto

import (
	"errors"
	"os"
	"testing"
	"time"
)

// TestOpenRegularHostFIFO: on wasip1 the open cannot be non-blocking, so
// openRegular must refuse a host-made FIFO by its stat, before the open that
// would wait for a writer. CI makes the FIFO on the host and passes its path
// in GITPROTO_WASI_FIFO.
func TestOpenRegularHostFIFO(t *testing.T) {
	fifo := os.Getenv("GITPROTO_WASI_FIFO")
	if fifo == "" {
		t.Skip("GITPROTO_WASI_FIFO not set: no host-made FIFO to test")
	}
	done := make(chan error, 1)
	go func() {
		f, err := openRegular(fifo, 1<<20)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errNotRegular) {
			t.Fatalf("openRegular(host FIFO) = %v, want errNotRegular", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("openRegular blocked on a host FIFO")
	}
}
