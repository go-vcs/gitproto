//go:build unix

package repo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/go-vcs/gitproto/packfile"
)

// within fails the test if f does not return in five seconds: a FIFO must be
// refused, not waited on.
func within(t *testing.T, f func() error) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- f() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Open blocked")
		return nil
	}
}

func openIn(t *testing.T, d string, o Options) error {
	t.Helper()
	if o.SkipOwnership == false {
		o.SkipOwnership = true
	}
	return within(t, func() error {
		r, err := Open(d, o)
		if err == nil {
			r.Close()
		}
		return err
	})
}

func TestHostileFiles(t *testing.T) {
	mkfifo := func(p string) {
		os.Remove(p)
		if err := unix.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("FIFO HEAD", func(t *testing.T) {
		d := minimal(t)
		mkfifo(filepath.Join(d, "HEAD"))
		if err := openIn(t, d, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("FIFO config", func(t *testing.T) {
		d := minimal(t)
		mkfifo(filepath.Join(d, "config"))
		if err := openIn(t, d, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("FIFO commondir", func(t *testing.T) {
		d := minimal(t)
		mkfifo(filepath.Join(d, "commondir"))
		if err := openIn(t, d, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("FIFO gitfile", func(t *testing.T) {
		d := minimal(t)
		g := filepath.Join(filepath.Dir(d), "gf")
		mkfifo(g)
		if err := openIn(t, g, Options{}); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("FIFO as the git dir", func(t *testing.T) {
		g := filepath.Join(t.TempDir(), "f")
		mkfifo(g)
		if err := openIn(t, g, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("config is /dev/zero", func(t *testing.T) {
		d := minimal(t)
		if err := os.Symlink("/dev/zero", filepath.Join(d, "config")); err != nil {
			t.Fatal(err)
		}
		if err := openIn(t, d, Options{}); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("config /dev/zero under Confine", func(t *testing.T) {
		d := minimal(t)
		os.Symlink("/dev/zero", filepath.Join(d, "config"))
		err := openIn(t, d, Options{Confine: filepath.Dir(d)})
		if !errors.Is(err, ErrConfined) {
			t.Fatal(err)
		}
	})
	t.Run("config 1 MiB + 1", func(t *testing.T) {
		d := minimal(t)
		b := make([]byte, 1<<20+1)
		for i := range b {
			b[i] = '#'
		}
		os.WriteFile(filepath.Join(d, "config"), b, 0o644)
		if err := openIn(t, d, Options{}); !errors.Is(err, packfile.ErrLimit) {
			t.Fatal(err)
		}
	})
	t.Run("sparse 1 GiB config", func(t *testing.T) {
		d := minimal(t)
		f, err := os.Create(filepath.Join(d, "config"))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(1 << 30); err != nil {
			t.Skip("no sparse files")
		}
		f.Close()
		start := time.Now()
		if err := openIn(t, d, Options{}); !errors.Is(err, packfile.ErrLimit) {
			t.Fatal(err)
		}
		if time.Since(start) > time.Second {
			t.Fatal("read the file instead of refusing its size")
		}
	})
	t.Run("HEAD 8 KiB + 1", func(t *testing.T) {
		d := minimal(t)
		b := append([]byte("ref: refs/"), make([]byte, 8<<10)...)
		for i := 10; i < len(b); i++ {
			b[i] = 'a'
		}
		os.WriteFile(filepath.Join(d, "HEAD"), b, 0o644)
		if err := openIn(t, d, Options{}); !errors.Is(err, packfile.ErrLimit) {
			t.Fatal(err)
		}
	})
	t.Run("gitfile 8 KiB + 1", func(t *testing.T) {
		d := minimal(t)
		g := filepath.Join(filepath.Dir(d), "gf")
		b := append([]byte("gitdir: "), make([]byte, 8<<10)...)
		for i := 8; i < len(b); i++ {
			b[i] = 'a'
		}
		os.WriteFile(g, b, 0o644)
		if err := openIn(t, g, Options{}); !errors.Is(err, packfile.ErrLimit) {
			t.Fatal(err)
		}
	})
	t.Run("NUL in gitfile", func(t *testing.T) {
		d := minimal(t)
		g := filepath.Join(filepath.Dir(d), "gf")
		os.WriteFile(g, []byte("gitdir: "+d+"\x00/x\n"), 0o644)
		if err := openIn(t, g, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("symlink loop", func(t *testing.T) {
		d := minimal(t)
		os.Symlink("config", filepath.Join(d, "config"))
		if err := openIn(t, d, Options{}); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("HEAD is a directory", func(t *testing.T) {
		d := minimal(t)
		os.Remove(filepath.Join(d, "HEAD"))
		os.Mkdir(filepath.Join(d, "HEAD"), 0o755)
		if err := openIn(t, d, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
}

func TestConfine(t *testing.T) {
	base := real(t, t.TempDir())
	inside := filepath.Join(base, "in")
	d := filepath.Join(inside, "r.git")
	for _, s := range []string{"refs", "objects"} {
		os.MkdirAll(filepath.Join(d, s), 0o755)
	}
	write(t, filepath.Join(d, "HEAD"), "ref: refs/heads/main\n")
	outside := filepath.Join(base, "out")
	os.MkdirAll(filepath.Join(outside, "objects"), 0o755)
	os.MkdirAll(filepath.Join(outside, "refs"), 0o755)
	write(t, filepath.Join(outside, "HEAD"), "ref: refs/heads/main\n")

	if err := openIn(t, d, Options{Confine: inside}); err != nil {
		t.Fatal(err)
	}
	// The git dir itself outside.
	if err := openIn(t, outside, Options{Confine: inside}); !errors.Is(err, ErrConfined) {
		t.Fatalf("outside: %v", err)
	}
	// commondir by absolute path, by "..", through a symlink.
	for name, c := range map[string]string{"absolute": outside, "dotdot": "../../out"} {
		write(t, filepath.Join(d, "commondir"), c+"\n")
		if err := openIn(t, d, Options{Confine: inside}); !errors.Is(err, ErrConfined) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	write(t, filepath.Join(d, "commondir"), "lnk\n")
	if err := os.Symlink(outside, filepath.Join(d, "lnk")); err != nil {
		t.Fatal(err)
	}
	if err := openIn(t, d, Options{Confine: inside}); !errors.Is(err, ErrConfined) {
		t.Fatalf("symlink: %v", err)
	}
	os.Remove(filepath.Join(d, "commondir"))
	// objects as a symlink out of the root.
	os.RemoveAll(filepath.Join(d, "objects"))
	os.Symlink(filepath.Join(outside, "objects"), filepath.Join(d, "objects"))
	if err := openIn(t, d, Options{Confine: inside}); !errors.Is(err, ErrConfined) {
		t.Fatalf("objects symlink: %v", err)
	}
	// os.Root never follows an absolute symlink, confined or not: refused.
	if err := openIn(t, d, Options{}); !errors.Is(err, ErrConfined) {
		t.Fatalf("absolute symlink without Confine: %v", err)
	}
	// The git dir's own handle confines its children: a relative symlink out
	// of the git dir is refused too; Options.ObjectsDir is the way to relocate.
	os.Remove(filepath.Join(d, "objects"))
	os.Symlink("../../out/objects", filepath.Join(d, "objects"))
	if err := openIn(t, d, Options{}); !errors.Is(err, ErrConfined) {
		t.Fatalf("relative symlink out of the git dir: %v", err)
	}
	os.Remove(filepath.Join(d, "objects"))
	if err := openIn(t, d, Options{ObjectsDir: filepath.Join(outside, "objects")}); err != nil {
		t.Fatalf("ObjectsDir: %v", err)
	}
	if err := openIn(t, d, Options{Confine: inside, ObjectsDir: filepath.Join(outside, "objects")}); !errors.Is(err, ErrConfined) {
		t.Fatalf("ObjectsDir outside Confine: %v", err)
	}
}

func TestIsEscapePinned(t *testing.T) {
	base := t.TempDir()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, err = root.Stat("../x")
	if !isEscape(err) {
		t.Fatalf("os.Root's escape error changed: %v", err)
	}
	if isEscape(nil) || isEscape(os.ErrNotExist) {
		t.Fatal("false positive")
	}
}

// swapConfig makes each of the next opens of config find another file than the
// one just stat'ed, once per content. The replacements all exist beforehand, so
// that none can be given the inode of the file it replaces.
func swapConfig(t *testing.T, d string, contents ...string) (opens *int) {
	t.Helper()
	next := func(i int) string { return filepath.Join(filepath.Dir(d), fmt.Sprintf("other%d", i)) }
	for i, c := range contents {
		write(t, next(i), c)
	}
	old := sys.open
	t.Cleanup(func() { sys.open = old })
	opens = new(int)
	sys.open = func(root *os.Root, name string) (*os.File, error) {
		if name == "config" {
			if *opens < len(contents) {
				if err := os.Rename(next(*opens), filepath.Join(d, "config")); err != nil {
					t.Error(err)
				}
			}
			*opens++
		}
		return old(root, name)
	}
	return opens
}

// A config that is another file at every open is refused.
func TestSwapBetweenStatAndOpen(t *testing.T) {
	d := minimal(t)
	write(t, filepath.Join(d, "config"), "[core]\n")
	contents := make([]string, swapRetries+1)
	for i := range contents {
		contents[i] = "[core]\n"
	}
	opens := swapConfig(t, d, contents...)
	if err := openIn(t, d, Options{}); !errors.Is(err, ErrNotRepository) || !strings.Contains(err.Error(), "changed while it was opened") {
		t.Fatalf("got %v", err)
	}
	if *opens != swapRetries+1 {
		t.Fatalf("%d opens, want %d", *opens, swapRetries+1)
	}
}

// A config replaced once is read again, and it is the new file that is judged.
func TestSwapOnceBetweenStatAndOpen(t *testing.T) {
	for _, c := range []struct {
		name, content string
		want          error
	}{
		{"valid", "[core]\n\tbare = true\n", nil},
		{"unsupported", "[core]\n\trepositoryformatversion = 99\n", ErrUnsupported},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := minimal(t)
			write(t, filepath.Join(d, "config"), "[core]\n")
			opens := swapConfig(t, d, c.content)
			if err := openIn(t, d, Options{}); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			if *opens != 2 {
				t.Fatalf("%d opens, want 2", *opens)
			}
		})
	}
}

func TestOwnerUnix(t *testing.T) {
	d := minimal(t)
	// Our own files: Open with the real platform and no escape hatch.
	r, err := Open(d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	// Not ours: root's directory, when we are not root.
	if os.Geteuid() != 0 {
		if _, err := Open("/", Options{}); !errors.Is(err, ErrUnsafe) && !errors.Is(err, ErrNotRepository) {
			t.Fatalf("got %v", err)
		}
	}
}
