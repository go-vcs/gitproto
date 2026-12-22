// SPDX-License-Identifier: BSD-3-Clause

//go:build unix && !aix && !solaris

package gitproto

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// hashFile reads the file it opened, not the one it was told about: a different
// file of the same kind, and a FIFO that took the place of a regular file, are
// both refused.
func TestHashFileRefusesWhatIsNotTheLstatedFile(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("same size"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "p"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	c := &wtCheck{ctx: context.Background(), root: root, opt: WorktreeOptions{MaxFileBytes: 1 << 20}.withDefaults()}
	lst := func(n string) os.FileInfo {
		fi, err := root.Lstat(n)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	if _, _, err := c.hashFile("a", lst("a")); err != nil {
		t.Fatalf("the file that was lstat-ed: %v", err)
	}
	_, _, err = c.hashFile("b", lst("a"))
	if err == nil || !strings.Contains(err.Error(), "changed while it was read") {
		t.Fatalf("another regular file of the same size: %v", err)
	}
	// The same file, but not a regular one. A reader that went on would block,
	// so the answer is awaited with a deadline: a wrong answer, not a hang.
	pl := lst("p")
	done := make(chan error, 1)
	go func() {
		_, _, err := c.hashFile("p", pl)
		done <- err
	}()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO: hashFile went on reading it")
	}
	if err == nil || !strings.Contains(err.Error(), "changed while it was read") {
		t.Fatalf("a FIFO: %v", err)
	}
}
