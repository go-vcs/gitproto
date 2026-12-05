package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// These tests need no git binary: the trees are built by hand, so they run
// wherever the suite runs (mutation sweeps included).

func handRepo(t *testing.T, wt string) {
	t.Helper()
	g := filepath.Join(wt, ".git")
	write(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
	for _, s := range []string{"refs", "objects"} {
		mkdir(t, filepath.Join(g, s))
	}
}

func TestDiscoverHandBuilt(t *testing.T) {
	w := real(t, t.TempDir())
	handRepo(t, w)
	deep := mkdir(t, filepath.Join(w, "a", "b"))
	r, err := Discover(deep, Options{Ceilings: []string{filepath.Dir(w)}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.GitDir != filepath.Join(w, ".git") || r.WorkTree != w || r.Bare || r.InsideGitDir {
		t.Fatalf("%+v", r)
	}
	// start inside the git dir: bare-shaped candidate at .git
	in, err := Discover(filepath.Join(w, ".git", "refs"), Options{Ceilings: []string{filepath.Dir(w)}})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if !in.InsideGitDir || in.GitDir != filepath.Join(w, ".git") {
		t.Fatalf("%+v", in)
	}
}

func TestDiscoverEmptyStart(t *testing.T) {
	if _, err := Discover("", Options{}); !errors.Is(err, ErrNotRepository) {
		t.Fatal(err)
	}
	w := real(t, t.TempDir())
	handRepo(t, w)
	r, err := Discover("", Options{GitDir: filepath.Join(w, ".git")})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

func TestDiscoverInjectedFailures(t *testing.T) {
	w := real(t, t.TempDir())
	handRepo(t, w)
	conf := mkdir(t, filepath.Join(w, "c"))
	boom := errors.New("boom")
	restore := func() func() {
		abs, eval, st := sys.abs, sys.eval, sys.statPath
		return func() { sys.abs, sys.eval, sys.statPath = abs, eval, st }
	}
	t.Run("abs of Confine", func(t *testing.T) {
		defer restore()()
		sys.abs = func(p string) (string, error) {
			if p == conf {
				return "", boom
			}
			return filepath.Abs(p)
		}
		if _, err := Discover(conf, Options{Confine: conf}); !errors.Is(err, ErrConfined) {
			t.Fatal(err)
		}
	})
	t.Run("eval of Confine", func(t *testing.T) {
		defer restore()()
		ev := sys.eval
		sys.eval = func(p string) (string, error) {
			if p == conf {
				return "", boom
			}
			return ev(p)
		}
		if _, err := Discover(conf, Options{Confine: conf}); !errors.Is(err, ErrConfined) {
			t.Fatal(err)
		}
	})
	t.Run("abs of start", func(t *testing.T) {
		defer restore()()
		sys.abs = func(p string) (string, error) { return "", boom }
		if _, err := Discover(conf, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("stat of start", func(t *testing.T) {
		defer restore()()
		st := sys.statPath
		sys.statPath = func(p string) (fs.FileInfo, error) {
			if p == conf {
				return nil, boom
			}
			return st(p)
		}
		if _, err := Discover(conf, Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
}

func TestLooksLikeGitDir(t *testing.T) {
	c := &opener{}
	mk := func(files map[string]string, dirs ...string) string {
		d := real(t, t.TempDir())
		for n, v := range files {
			write(t, filepath.Join(d, n), v)
		}
		for _, n := range dirs {
			mkdir(t, filepath.Join(d, n))
		}
		return d
	}
	head := map[string]string{"HEAD": "ref: refs/heads/x\n"}
	for _, tc := range []struct {
		name string
		d    string
		want bool
	}{
		{"empty", mk(nil), false},
		{"objects and refs without HEAD", mk(nil, "objects", "refs"), false},
		{"HEAD only", mk(head), false},
		{"HEAD and commondir", mk(map[string]string{"HEAD": "x", "commondir": "../"}), true},
		{"HEAD, objects, refs", mk(head, "objects", "refs"), true},
		{"objects is a file", mk(map[string]string{"HEAD": "x", "objects": "f"}, "refs"), false},
		{"refs is a file", mk(map[string]string{"HEAD": "x", "refs": "f"}, "objects"), false},
		{"refs missing", mk(head, "objects"), false},
		{"objects missing", mk(head, "refs"), false},
	} {
		if got := c.looksLikeGitDir(tc.d); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	// A dangling HEAD symlink still counts as a HEAD (it is a refusal for Open
	// to make, not a reason to skip).
	d := mk(nil, "objects", "refs")
	if err := os.Symlink("nowhere", filepath.Join(d, "HEAD")); err != nil {
		t.Skip(err)
	}
	if !c.looksLikeGitDir(d) {
		t.Error("dangling HEAD")
	}
}

func TestDiscoverBareShapedErrorsAreNotSkipped(t *testing.T) {
	w := real(t, t.TempDir())
	g := filepath.Join(w, "b")
	write(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
	mkdir(t, filepath.Join(g, "refs"))
	mkdir(t, filepath.Join(g, "objects"))
	plat := hostPlatform()
	plat.owner = func(*os.File, os.FileInfo) (string, error) { return "99999", nil }
	if _, err := discover(g, Options{Bare: BareAll}, plat); !errors.Is(err, ErrUnsafe) {
		t.Fatal(err)
	}
}

func TestDiscoverUnshapedDirIsNotOpened(t *testing.T) {
	w := real(t, t.TempDir())
	d := mkdir(t, filepath.Join(w, "x"))
	write(t, filepath.Join(d, "HEAD"), "ref: refs/heads/main\n") // HEAD only
	calls := 0
	plat := hostPlatform()
	plat.owner = func(f *os.File, fi os.FileInfo) (string, error) {
		calls++
		return "", errors.New("owner must not be asked")
	}
	_, err := discover(d, Options{Ceilings: []string{w}}, plat)
	if !errors.Is(err, ErrNotFound) || calls != 0 {
		t.Fatalf("%v, owner asked %d times", err, calls)
	}
}

func TestHostDev(t *testing.T) {
	if hostDevUnsupported {
		t.Skip("no st_dev")
	}
	d := t.TempDir()
	dev, ok, err := hostDev(d)
	if err != nil || !ok {
		t.Fatalf("%v %v %v", dev, ok, err)
	}
	if _, _, err := hostDev(filepath.Join(d, "missing")); err == nil {
		t.Fatal("missing path")
	}
}

// A directory with the shape of a git dir that Open refuses as not a
// repository (a HEAD that is not one) is skipped: the walk goes on upward.
func TestDiscoverClimbsPastAnInvalidShapedDir(t *testing.T) {
	w := real(t, t.TempDir())
	handRepo(t, w)
	sub := filepath.Join(w, "sub")
	write(t, filepath.Join(sub, "HEAD"), "garbage\n")
	mkdir(t, filepath.Join(sub, "refs"))
	mkdir(t, filepath.Join(sub, "objects"))
	r, err := Discover(sub, Options{Ceilings: []string{filepath.Dir(w)}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.GitDir != filepath.Join(w, ".git") {
		t.Fatalf("%+v", r)
	}
}
