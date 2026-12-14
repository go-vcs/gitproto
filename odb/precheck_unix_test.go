//go:build unix

package odb

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestReadConfigStatsBeforeOpening: a FIFO in place of the config is refused by
// the stat, before readConfig reaches its open (the stat-before-open that
// narrows the wasip1 residual, internal/nonblock/other.go).
func TestReadConfigStatsBeforeOpening(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config")
	if err := unix.Mkfifo(p, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	old := sys.openPath
	sys.openPath = func(string) (*os.File, error) {
		t.Error("readConfig opened a FIFO instead of refusing it by stat")
		return nil, errors.New("opened")
	}
	t.Cleanup(func() { sys.openPath = old })

	done := make(chan error, 1)
	go func() {
		_, err := readConfig(p)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("readConfig(FIFO) = %v, want the not-a-regular-file refusal", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("readConfig blocked on a FIFO")
	}
}
