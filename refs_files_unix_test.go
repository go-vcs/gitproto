//go:build unix

package gitproto

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A FIFO where a regular file belongs is an error at once, not a wait for a
// writer and not a delegation to git (which would block on it). native has a
// deadline: a read that waits fails the test instead of hanging it. (This is
// the #31 defect: a ref swapped for a FIFO after it was looked at.)
func TestFIFORefIsRefusedNotAwaited(t *testing.T) {
	for _, name := range []string{"HEAD", "packed-refs", "config", "refs/heads/f"} {
		g := layout(t, map[string]string{"packed-refs": ""})
		r := openRepo(t, g.Dir) // opened while the files are regular: the swap comes after
		p := filepath.Join(g.Dir, name)
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		ng := NewGitRepo(r)
		ng.Git = g.Git
		_, err := native(t, ng)
		if err == nil || errors.Is(err, errUnsupported) {
			t.Errorf("%s as a FIFO: %v, want a hard error", name, err)
		}
	}
}
