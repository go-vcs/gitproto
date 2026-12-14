//go:build unix

package gitproto

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestOpenRegularStatsBeforeOpening proves the stat-before-open that narrows
// the wasip1 residual (internal/nonblock/other.go): with a FIFO at the path the
// open seam must never be reached. On unix the O_NONBLOCK open would also
// return at once, so only a seam that fails the test tells the two apart.
func TestOpenRegularStatsBeforeOpening(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config")
	if err := unix.Mkfifo(p, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	openFn = func(string) (*os.File, error) {
		t.Error("openRegular opened a FIFO instead of refusing it by stat")
		return nil, errors.New("opened")
	}
	t.Cleanup(func() { openFn = openNonblock })

	done := make(chan error, 1)
	go func() {
		f, err := openRegular(p, 4096)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errNotRegular) {
			t.Fatalf("openRegular(FIFO) = %v, want errNotRegular", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("openRegular blocked on a FIFO")
	}
}
