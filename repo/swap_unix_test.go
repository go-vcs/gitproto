//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/packfile"
)

const swapRetries = nonblock.SwapRetries

// A writer that replaces a file by rename (git does it for every ref update)
// between the stat and the open is a lost race, not a hostile file: the read
// starts over, a bounded number of times, and every check runs again.

// swapRoot is a directory holding f ("hello") and other ("x"), and the stat of
// other, which stands for "the descriptor is not the file the name was".
func swapRoot(t *testing.T) (dir string, root *os.Root, other fs.FileInfo) {
	t.Helper()
	dir = tree(t)
	write(t, filepath.Join(dir, "f"), "hello")
	write(t, filepath.Join(dir, "other"), "x")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	if other, err = os.Stat(filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	old := sys
	t.Cleanup(func() { sys = old })
	return dir, root, other
}

func TestReadSmallReadsAgainAfterASwap(t *testing.T) {
	_, root, other := swapRoot(t)
	base := sys
	for swaps := 0; swaps <= swapRetries+1; swaps++ {
		var opened []*os.File
		sys.open = func(r *os.Root, n string) (*os.File, error) {
			f, err := base.open(r, n)
			if err == nil {
				opened = append(opened, f)
			}
			return f, err
		}
		calls := 0
		sys.fstat = func(f *os.File) (fs.FileInfo, error) {
			if calls++; calls <= swaps {
				return other, nil
			}
			return base.fstat(f)
		}
		owned := 0
		b, _, err := readSmallOwn(root, "f", "f", 10, func(f *os.File, fi fs.FileInfo) error {
			owned++
			if got, err := f.Stat(); err != nil || !os.SameFile(got, fi) {
				t.Errorf("%d swaps: own saw a file and the stat of another (%v)", swaps, err)
			}
			return nil
		}, swapRetries)
		if swaps <= swapRetries {
			if err != nil || string(b) != "hello" || owned != 1 || len(opened) != swaps+1 {
				t.Errorf("%d swaps: %q, %v, own ran %d times, %d opens", swaps, b, err, owned, len(opened))
			}
		} else if !errors.Is(err, ErrNotRepository) || !strings.Contains(err.Error(), "changed while it was opened") || b != nil || owned != 0 || len(opened) != swapRetries+1 {
			t.Errorf("%d swaps: %q, %v, own ran %d times, %d opens; want the refusal", swaps, b, err, owned, len(opened))
		}
		for i, f := range opened {
			if _, err := f.Stat(); err == nil {
				t.Errorf("%d swaps: descriptor %d left open", swaps, i)
			}
		}
	}
}

// Every pass runs every check: what the file became is judged as it would have
// been the first time.
func TestReadSmallChecksAgainAfterASwap(t *testing.T) {
	for _, c := range []struct {
		name   string
		become func(t *testing.T, p string)
		is     error
		msg    string
	}{
		{"fifo", func(t *testing.T, p string) {
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Skip(err)
			}
		}, ErrNotRepository, "not a regular file"},
		{"directory", func(t *testing.T, p string) { mkdirs(t, p) }, ErrNotRepository, "not a regular file"},
		{"larger than the bound", func(t *testing.T, p string) { write(t, p, "0123456789a") }, packfile.ErrLimit, "larger than the bound"},
		{"absent", func(*testing.T, string) {}, fs.ErrNotExist, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, root, other := swapRoot(t)
			p := filepath.Join(dir, "f")
			sys.fstat = func(*os.File) (fs.FileInfo, error) {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				c.become(t, p)
				return other, nil
			}
			err := within(t, func() error {
				_, err := readSmall(root, "f", "f", 10)
				return err
			})
			if !errors.Is(err, c.is) || !strings.Contains(err.Error(), c.msg) {
				t.Errorf("got %v, want %v (%q)", err, c.is, c.msg)
			}
		})
	}
}
