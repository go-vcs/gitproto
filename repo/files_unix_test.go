//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// HEAD and per-worktree refs come from the linked git dir, everything else
// from the common one.
func TestReadFileRouting(t *testing.T) {
	c, w := linked(t)
	write(t, filepath.Join(c, "packed-refs"), "common\n")
	write(t, filepath.Join(c, "refs", "heads", "m"), "shared\n")
	mkdirs(t, filepath.Join(w, "refs", "bisect"))
	write(t, filepath.Join(w, "refs", "bisect", "bad"), "mine\n")
	r := openAt(t, w, Options{})
	for _, tc := range []struct{ name, want string }{
		{"HEAD", "ref: refs/heads/w\n"},
		{"packed-refs", "common\n"},
		{"refs/heads/m", "shared\n"},
		{"refs/bisect/bad", "mine\n"},
		{"/refs/heads/m/", "shared\n"}, // slashes around a name are trimmed
	} {
		b, err := r.ReadFile(tc.name, 100)
		if err != nil || string(b) != tc.want {
			t.Errorf("%s: %q %v, want %q", tc.name, b, err, tc.want)
		}
	}
	if _, err := r.ReadFile("refs/heads/none", 100); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

// A file swapped for a FIFO after Open is refused at once, never awaited: the
// read is an open on the handle (O_NONBLOCK), an fstat and a bounded read.
func TestReadFileFIFOSwapUnderDeadline(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "refs", "heads", "f"), "x\n")
	r := openAt(t, d, Options{})
	for _, n := range []string{"HEAD", "refs/heads/f"} {
		p := filepath.Join(d, filepath.FromSlash(n))
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		err := within(t, func() error { _, err := r.ReadFile(n, 100); return err })
		if err == nil {
			t.Errorf("%s: read a FIFO", n)
		}
	}
	// A directory swapped for a FIFO is refused by ReadDir the same way.
	swapForFIFO(t, filepath.Join(d, "refs"))
	if err := within(t, func() error { _, err := r.ReadDir("refs", 10); return err }); err == nil {
		t.Error("ReadDir on a FIFO")
	}
}
