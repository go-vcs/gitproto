//go:build unix

package odb

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/packfile"
	"golang.org/x/sys/unix"
)

// A file or a directory replaced between the look and the open is opened again,
// a bounded number of times; the last pass still refuses.
func TestOpenBelowOpensAgainAfterASwap(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"d", "e"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"+n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	base := sys
	t.Cleanup(func() { sys = base })

	for _, c := range []struct {
		name, other string
		open        func(*os.Root, string, string) (*os.File, fs.FileInfo, error)
	}{{"fd", "fe", openRegular}, {"d", "e", openDir}} {
		other, err := os.Stat(filepath.Join(dir, c.other))
		if err != nil {
			t.Fatal(err)
		}
		for swaps := 0; swaps <= nonblock.SwapRetries+1; swaps++ {
			var opened []*os.File
			sys.open = func(r *os.Root, n string) (*os.File, error) {
				f, err := base.open(r, n)
				if err == nil {
					opened = append(opened, f)
				}
				return f, err
			}
			calls := 0
			sys.stat = func(f *os.File) (fs.FileInfo, error) {
				if calls++; calls <= swaps {
					return other, nil
				}
				return base.stat(f)
			}
			f, fi, err := c.open(root, c.name, c.name)
			refused := swaps > nonblock.SwapRetries
			if want := min(swaps, nonblock.SwapRetries) + 1; len(opened) != want {
				t.Errorf("%s, %d swaps: %d opens, want %d", c.name, swaps, len(opened), want)
			}
			if refused {
				wantMsg(t, c.name, err, packfile.ErrCorrupt, "changed while it was opened")
				if f != nil || fi != nil {
					t.Errorf("%s: a refusal returned a file", c.name)
				}
			} else if err != nil {
				t.Errorf("%s, %d swaps: %v", c.name, swaps, err)
			} else {
				if got, err := f.Stat(); err != nil || f != opened[swaps] || !os.SameFile(got, fi) {
					t.Errorf("%s, %d swaps: the file returned is not the last one opened (%v)", c.name, swaps, err)
				}
				f.Close()
			}
			for i, f := range opened {
				if _, err := f.Stat(); err == nil {
					t.Errorf("%s, %d swaps: descriptor %d left open", c.name, swaps, i)
				}
			}
		}
	}
}

// Every pass runs every check on what the name has become.
func TestOpenRegularChecksAgainAfterASwap(t *testing.T) {
	for _, c := range []struct {
		name   string
		become func(p string) error
		is     error
		msg    string
	}{
		{"fifo", func(p string) error { return unix.Mkfifo(p, 0o600) }, packfile.ErrCorrupt, "not a regular file"},
		{"symlink", func(p string) error { return os.Symlink("other", p) }, packfile.ErrCorrupt, "not a regular file"},
		{"directory", func(p string) error { return os.Mkdir(p, 0o755) }, packfile.ErrCorrupt, "not a regular file"},
		{"absent", func(string) error { return nil }, fs.ErrNotExist, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, n := range []string{"f", "other"} {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			other, err := os.Stat(filepath.Join(dir, "other"))
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "f")
			swapStat(t, func(*os.File) (fs.FileInfo, error) {
				if err := errors.Join(os.Remove(p), c.become(p)); err != nil {
					t.Error(err)
				}
				return other, nil
			})
			within(t, c.name, 10*time.Second, func() {
				_, _, err := openRegular(root, "f", "f")
				if c.msg == "" {
					if !errors.Is(err, c.is) {
						t.Errorf("got %v, want %v", err, c.is)
					}
					return
				}
				wantMsg(t, c.name, err, c.is, c.msg)
			})
		})
	}
}
