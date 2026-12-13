//go:build unix

package nonblock

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestFlagIsONonblock fails if a build tag ever selects other.go on a unix
// platform: Flag would then be zero and every open of a FIFO would block.
func TestFlagIsONonblock(t *testing.T) {
	if Flag == 0 || Flag != syscall.O_NONBLOCK {
		t.Fatalf("Flag = %#x, want syscall.O_NONBLOCK = %#x", Flag, syscall.O_NONBLOCK)
	}
}

// TestFlagOpensAFIFOWithoutWaiting opens a FIFO that has no writer with Flag:
// the open must return, not wait for a writer.
func TestFlagOpensAFIFOWithoutWaiting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(p, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(p, os.O_RDONLY|Flag, 0)
		if err == nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("open with Flag: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("open of a FIFO with no writer blocked despite Flag")
	}
}
