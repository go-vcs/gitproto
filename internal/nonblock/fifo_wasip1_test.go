//go:build wasip1

package nonblock

import (
	"os"
	"testing"
	"time"
)

// fifoEnv names a FIFO the HOST made (wasip1 cannot mkfifo): CI creates one
// and runs this test under a WASI runtime with the environment inherited.
const fifoEnv = "GITPROTO_WASI_FIFO"

// TestNotRegularHostFIFO: a FIFO made by the host is refused by the stat,
// before any open. A regular file in the same runtime is accepted. Measured
// there, the FIFO's WASI file type is not FILETYPE_REGULAR_FILE while its Go
// mode carries no type bit.
func TestNotRegularHostFIFO(t *testing.T) {
	fifo := os.Getenv(fifoEnv)
	if fifo == "" {
		t.Skipf("%s not set: no host-made FIFO to test", fifoEnv)
	}
	reg := t.TempDir() + "/reg"
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode, bad, err := NotRegular(reg); err != nil || bad {
		t.Errorf("regular file refused (%v, %v)", mode, err)
	}
	done := make(chan bool, 1)
	go func() {
		_, bad, err := NotRegular(fifo)
		done <- bad && err == nil
	}()
	select {
	case bad := <-done:
		if !bad {
			t.Error("NotRegular(host FIFO) = false: a FIFO would be opened")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("NotRegular blocked on a host FIFO")
	}
}
