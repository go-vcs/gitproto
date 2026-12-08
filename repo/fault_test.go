//go:build unix

package repo

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// track installs wrappers that record every root opened; after a failed Open
// each must be closed (Stat(".") fails on a closed root).
func track(t *testing.T) func() {
	t.Helper()
	old := sys
	t.Cleanup(func() { sys = old })
	var roots []*os.Root
	sys.openBase = func(d string) (*os.Root, error) {
		r, err := old.openBase(d)
		if err == nil {
			roots = append(roots, r)
		}
		return r, err
	}
	sys.openRoot = func(root *os.Root, n string) (*os.Root, error) {
		r, err := old.openRoot(root, n)
		if err == nil {
			roots = append(roots, r)
		}
		return r, err
	}
	return func() {
		t.Helper()
		for i, r := range roots {
			if _, err := r.Stat("."); err == nil {
				t.Errorf("root %d left open after a failed Open", i)
			}
		}
	}
}

type fixture struct {
	name    string
	confine bool
	open    func(t *testing.T) (*Repository, error)
}

func tree(t *testing.T) string { return real(t, t.TempDir()) }

func mkdirs(t *testing.T, ps ...string) {
	t.Helper()
	for _, p := range ps {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// fixtures cover every optional step of open.
func fixtures() []fixture {
	skip := func(o Options) Options { o.SkipOwnership = true; return o }
	return []fixture{
		{name: "gitfile+worktreeconfig+core.worktree+confine", confine: true, open: func(t *testing.T) (*Repository, error) {
			d := tree(t)
			g, wt := filepath.Join(d, "g"), filepath.Join(d, "wt")
			mkdirs(t, filepath.Join(g, "refs"), filepath.Join(g, "objects"), wt)
			write(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
			write(t, filepath.Join(g, "config"), "[core]\n\trepositoryformatversion = 1\n\tbare = false\n\tworktree = ../wt\n[extensions]\n\tworktreeconfig = true\n")
			write(t, filepath.Join(g, "config.worktree"), "[core]\n\tbare = false\n")
			write(t, filepath.Join(wt, ".git"), "gitdir: "+g+"\n")
			return Open(filepath.Join(wt, ".git"), skip(Options{Confine: d}))
		}},
		{name: "linked+options", open: func(t *testing.T) (*Repository, error) {
			d := tree(t)
			c, w, wt := filepath.Join(d, "c"), filepath.Join(d, "c", "worktrees", "w"), filepath.Join(d, "wt")
			mkdirs(t, filepath.Join(c, "refs"), filepath.Join(c, "objects"), w, wt)
			write(t, filepath.Join(w, "HEAD"), "ref: refs/heads/w\n")
			write(t, filepath.Join(w, "commondir"), "../..\n")
			write(t, filepath.Join(w, "gitdir"), filepath.Join(wt, ".git")+"\n")
			write(t, filepath.Join(wt, ".git"), "gitdir: "+w+"\n")
			return Open(w, skip(Options{WorkTree: wt, ObjectsDir: filepath.Join(c, "objects")}))
		}},
		{name: "commondir option", open: func(t *testing.T) (*Repository, error) {
			d := tree(t)
			c, w := filepath.Join(d, "c"), filepath.Join(d, "w")
			mkdirs(t, filepath.Join(c, "refs"), filepath.Join(c, "objects"), w)
			write(t, filepath.Join(w, "HEAD"), "ref: refs/heads/w\n")
			return Open(w, skip(Options{CommonDir: c}))
		}},
	}
}

// TestFaultSweep forces the nth call of every seam operation to fail, for every
// n, on every fixture: each must surface as an error of the right kind, return
// no Repository and leave no handle open.
func TestFaultSweep(t *testing.T) {
	ops := []string{"open", "stat", "lstat", "openRoot", "openBase", "fstat", "readAll", "abs", "eval"}
	for _, fx := range fixtures() {
		for _, op := range ops {
			t.Run(fx.name+"/"+op, func(t *testing.T) {
				base := sys
				defer func() { sys = base }()
				for n := 1; n < 200; n++ {
					sys = base
					calls := 0
					check := track(t)
					hit := func() bool { calls++; return calls == n }
					o := sys
					switch op {
					case "open":
						sys.open = func(r *os.Root, p string) (*os.File, error) {
							if hit() {
								return nil, errBoom
							}
							return o.open(r, p)
						}
					case "stat":
						sys.stat = func(r *os.Root, p string) (fs.FileInfo, error) {
							if hit() {
								return nil, errBoom
							}
							return o.stat(r, p)
						}
					case "lstat":
						sys.lstat = func(r *os.Root, p string) (fs.FileInfo, error) {
							if hit() {
								return nil, errBoom
							}
							return o.lstat(r, p)
						}
					case "openRoot":
						w := sys.openRoot
						sys.openRoot = func(r *os.Root, p string) (*os.Root, error) {
							if hit() {
								return nil, errBoom
							}
							return w(r, p)
						}
					case "openBase":
						w := sys.openBase
						sys.openBase = func(p string) (*os.Root, error) {
							if hit() {
								return nil, errBoom
							}
							return w(p)
						}
					case "fstat":
						sys.fstat = func(f *os.File) (fs.FileInfo, error) {
							if hit() {
								return nil, errBoom
							}
							return o.fstat(f)
						}
					case "readAll":
						sys.readAll = func(r io.Reader) ([]byte, error) {
							if hit() {
								return nil, errBoom
							}
							return o.readAll(r)
						}
					case "eval":
						sys.eval = func(p string) (string, error) {
							if hit() {
								return "", errBoom
							}
							return o.eval(p)
						}
					case "abs":
						sys.abs = func(p string) (string, error) {
							if hit() {
								return "", errBoom
							}
							return o.abs(p)
						}
					}
					r, err := fx.open(t)
					if calls < n {
						if err != nil {
							t.Fatalf("n=%d: fault never reached yet Open failed: %v", n, err)
						}
						r.Close()
						sys = o
						if n == 1 {
							t.Skipf("%s is not used by this fixture", op)
						}
						return
					}
					want := ErrNotRepository
					// Confine is resolved first: its abs and eval are call 1.
					if (op == "abs" || op == "eval" || op == "openBase") && fx.confine && n == 1 {
						want = ErrConfined
					}
					if want == ErrConfined && err != nil && !errors.Is(err, errBoom) {
						t.Fatalf("%s #%d: the cause was lost: %v", op, n, err)
					}
					if err == nil || r != nil || !errors.Is(err, want) {
						if r != nil {
							r.Close()
						}
						t.Fatalf("%s #%d: got (%v, %v), want nil and %v", op, n, r, err, want)
					}
					check()
					sys = o
				}
				t.Fatal("sweep did not terminate")
			})
		}
	}
}

func TestReadSmallKinds(t *testing.T) {
	d := tree(t)
	write(t, filepath.Join(d, "f"), "hello")
	write(t, filepath.Join(d, "other"), "x")
	mkdirs(t, filepath.Join(d, "dir"))
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	_, err = readSmall(root, "missing", "missing", 10)
	if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRepository) {
		t.Errorf("missing: %v", err)
	}
	// max+1 must not wrap at MaxInt64.
	if b, err := readSmall(root, "f", "f", math.MaxInt64); err != nil || string(b) != "hello" {
		t.Errorf("MaxInt64 bound: %q %v", b, err)
	}
	if b, err := readSmall(root, "f", "f", 5); err != nil || string(b) != "hello" {
		t.Errorf("exact bound: %q %v", b, err)
	}
	if _, err := readSmall(root, "f", "f", 4); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("size over bound: %v", err)
	}
	if _, err := readSmall(root, "dir", "dir", 10); !errors.Is(err, ErrNotRepository) || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}

	old := sys
	t.Cleanup(func() { sys = old })

	// open reports absence after a successful stat: still an absent file.
	sys.open = func(*os.Root, string) (*os.File, error) { return nil, fs.ErrNotExist }
	if _, err := readSmall(root, "f", "f", 10); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRepository) {
		t.Errorf("open absent: %v", err)
	}
	sys = old

	// the descriptor is a directory, or another file: refused.
	for _, c := range []struct{ name, msg string }{{"dir", "not a regular file"}, {"other", "changed while it was opened"}} {
		fi, err := os.Stat(filepath.Join(d, c.name))
		if err != nil {
			t.Fatal(err)
		}
		sys.fstat = func(*os.File) (fs.FileInfo, error) { return fi, nil }
		if _, err := readSmall(root, "f", "f", 10); !errors.Is(err, ErrNotRepository) || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("fstat %s: %v", c.name, err)
		}
	}
	sys = old

	// the file grew after the size check: the read bound catches it.
	sys.readAll = func(io.Reader) ([]byte, error) { return make([]byte, 6), nil }
	if _, err := readSmall(root, "f", "f", 5); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("grown file: %v", err)
	}
}

func TestPathGuards(t *testing.T) {
	long := strings.Repeat("a", maxPathBytes+1)
	c := &opener{baseDir: "/a/b", o: &Options{}}
	if _, err := c.rel("/a/b/" + long); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("rel long: %v", err)
	}
	if _, err := c.resolve("/a/b", long); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("resolve long: %v", err)
	}
	if _, err := c.rel("/a/c"); !errors.Is(err, ErrConfined) {
		t.Errorf("outside: %v", err)
	}
	if _, err := c.rel("/a"); !errors.Is(err, ErrConfined) {
		t.Errorf("parent: %v", err)
	}
	if r, err := c.rel("/a/b/..c"); err != nil || r != "..c" {
		t.Errorf("dotdot-named file: %q %v", r, err)
	}
	if r, err := c.rel("/a/b"); err != nil || r != "." {
		t.Errorf("itself: %q %v", r, err)
	}
}

func TestConfineKind(t *testing.T) {
	d := minimal(t)
	_, err := Open(d, Options{SkipOwnership: true, Confine: tree(t)})
	if !errors.Is(err, ErrConfined) {
		t.Errorf("got %v", err)
	}
}

func TestEmptyPathIsNotCwd(t *testing.T) {
	d := minimal(t)
	t.Chdir(d)
	if r, err := Open("", Options{SkipOwnership: true}); r != nil || !errors.Is(err, ErrNotRepository) {
		t.Fatalf("got %v, %v", r, err)
	}
}

// ownerAt makes exactly one file or directory look foreign. The verdict is
// about the OPENED handle's fstat, so the bad entry is identified by its inode.
func ownerAt(t *testing.T, bad string) platform {
	t.Helper()
	badFi, err := os.Stat(bad)
	if err != nil {
		t.Fatal(err)
	}
	return platform{
		owner: func(_ *os.File, fi fs.FileInfo) (string, error) {
			if os.SameFile(fi, badFi) {
				return "999", nil
			}
			return "1", nil
		},
		self: func() ([]string, error) { return []string{"1"}, nil },
	}
}

func TestOwnershipPerStep(t *testing.T) {
	d := tree(t)
	c, w, wt := filepath.Join(d, "c"), filepath.Join(d, "c", "worktrees", "w"), filepath.Join(d, "wt")
	mkdirs(t, filepath.Join(c, "refs"), filepath.Join(c, "objects"), w, wt)
	write(t, filepath.Join(w, "HEAD"), "ref: refs/heads/w\n")
	write(t, filepath.Join(w, "commondir"), "../..\n")
	gf := filepath.Join(d, "gf")
	write(t, gf, "gitdir: "+w+"\n")
	for _, tc := range []struct{ name, open, bad string }{
		{"gitfile", gf, gf},
		{"git dir", w, w},
		{"common dir", w, c},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := track(t)
			r, err := open(tc.open, Options{}, ownerAt(t, tc.bad))
			if r != nil || !errors.Is(err, ErrUnsafe) {
				t.Fatalf("got %v, %v", r, err)
			}
			check()
		})
	}
	t.Run("work tree", func(t *testing.T) {
		check := track(t)
		r, err := open(w, Options{WorkTree: wt}, ownerAt(t, wt))
		if r != nil || !errors.Is(err, ErrUnsafe) {
			t.Fatalf("got %v, %v", r, err)
		}
		check()
	})
}

// TestOpenFailures is a table of malformed repositories and the kind each is
// refused with, with no handle left open.
func TestOpenFailures(t *testing.T) {
	huge := strings.Repeat("a", 200)
	small := Limits{MaxSmallFile: 100, MaxConfigBytes: 64}
	big := Limits{MaxSmallFile: 1 << 20}
	longPath := strings.Repeat("a", maxPathBytes+1)
	type tc struct {
		name  string
		setup func(t *testing.T, d string) (string, Options) // d is a valid r.git
		want  error
	}
	file := func(rel, s string) func(t *testing.T, d string) (string, Options) {
		return func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, rel), s)
			return d, Options{}
		}
	}
	fileLim := func(rel, s string, l Limits) func(t *testing.T, d string) (string, Options) {
		return func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, rel), s)
			return d, Options{Limits: l}
		}
	}
	cases := []tc{
		{"no HEAD", func(t *testing.T, d string) (string, Options) {
			os.Remove(filepath.Join(d, "HEAD"))
			return d, Options{}
		}, ErrNotRepository},
		{"HEAD is a directory", func(t *testing.T, d string) (string, Options) {
			os.Remove(filepath.Join(d, "HEAD"))
			mkdirs(t, filepath.Join(d, "HEAD"))
			return d, Options{}
		}, ErrNotRepository},
		{"HEAD garbage", file("HEAD", "garbage\n"), ErrNotRepository},
		{"HEAD with NUL", file("HEAD", "ref: refs/heads/a\x00b\n"), ErrNotRepository},
		{"HEAD over bound", fileLim("HEAD", "ref: refs/heads/"+huge, small), packfile.ErrLimit},
		{"commondir over bound", fileLim("commondir", huge, small), packfile.ErrLimit},
		{"commondir is a directory", func(t *testing.T, d string) (string, Options) {
			mkdirs(t, filepath.Join(d, "commondir"))
			return d, Options{}
		}, ErrNotRepository},
		{"commondir empty", file("commondir", "\n"), ErrNotRepository},
		{"commondir path too long", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "commondir"), longPath)
			return d, Options{Limits: big}
		}, packfile.ErrLimit},
		{"refs is a file", func(t *testing.T, d string) (string, Options) {
			os.Remove(filepath.Join(d, "refs"))
			write(t, filepath.Join(d, "refs"), "x")
			return d, Options{}
		}, ErrNotRepository},
		{"config over bound", fileLim("config", "[core]\n\tbare = false\n\t"+huge+" = 1\n", small), packfile.ErrLimit},
		{"config is a directory", func(t *testing.T, d string) (string, Options) {
			mkdirs(t, filepath.Join(d, "config"))
			return d, Options{}
		}, ErrNotRepository},
		{"config syntax", file("config", "[core\n"), ErrUnsupported},
		{"config include", file("config", "[include]\n\tpath = x\n"), ErrUnsupported},
		{"format version 2", file("config", "[core]\n\trepositoryformatversion = 2\n"), ErrUnsupported},
		{"worktreeconfig=maybe in v0", file("config", "[extensions]\n\tworktreeconfig = maybe\n"), ErrUnsupported},
		{"config.worktree over bound", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "config"), "[extensions]\n\tworktreeconfig = true\n")
			write(t, filepath.Join(d, "config.worktree"), "[core]\n\t"+huge+" = 1\n")
			return d, Options{Limits: Limits{MaxConfigBytes: 100}}
		}, packfile.ErrLimit},
		{"config.worktree syntax", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "config"), "[extensions]\n\tworktreeconfig = true\n")
			write(t, filepath.Join(d, "config.worktree"), "[core\n")
			return d, Options{}
		}, ErrUnsupported},
		{"config.worktree is a directory", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "config"), "[extensions]\n\tworktreeconfig = true\n")
			mkdirs(t, filepath.Join(d, "config.worktree"))
			return d, Options{}
		}, ErrNotRepository},
		{"core.bare=maybe", file("config", "[core]\n\tbare = maybe\n"), ErrUnsupported},
		{"core.worktree missing", file("config", "[core]\n\tbare = false\n\tworktree = nowhere\n"), ErrNotRepository},
		{"core.worktree is a file", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "config"), "[core]\n\tbare = false\n\tworktree = wtfile\n")
			write(t, filepath.Join(d, "wtfile"), "x")
			return d, Options{}
		}, ErrNotRepository},
		{"core.worktree too long", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "config"), "[core]\n\tbare = false\n\tworktree = "+longPath+"\n")
			return d, Options{Limits: Limits{MaxConfigBytes: 1 << 20}}
		}, packfile.ErrLimit},
		{"gitfile garbage", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "foo"), "garbage\n")
			return filepath.Join(d, "foo"), Options{}
		}, ErrNotRepository},
		{"gitfile target too long", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "foo"), "gitdir: "+longPath+"\n")
			return filepath.Join(d, "foo"), Options{Limits: big}
		}, packfile.ErrLimit},
		{"gitfile target missing", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "foo"), "gitdir: "+filepath.Join(d, "nowhere")+"\n")
			return filepath.Join(d, "foo"), Options{}
		}, ErrNotRepository},
		{"gitfile names a gitfile", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "foo"), "gitdir: "+filepath.Join(d, "bar")+"\n")
			write(t, filepath.Join(d, "bar"), "gitdir: "+d+"\n")
			return filepath.Join(d, "foo"), Options{}
		}, ErrUnsupported},
		{"gitfile over bound", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "foo"), "gitdir: "+huge+"\n")
			return filepath.Join(d, "foo"), Options{Limits: small}
		}, packfile.ErrLimit},
		{"worktree option not a directory", func(t *testing.T, d string) (string, Options) {
			write(t, filepath.Join(d, "wtfile"), "x")
			return d, Options{WorkTree: filepath.Join(d, "wtfile")}
		}, ErrNotRepository},
		{"worktree option missing", func(t *testing.T, d string) (string, Options) {
			return d, Options{WorkTree: filepath.Join(d, "nowhere")}
		}, ErrNotRepository},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := minimal(t)
			p, o := c.setup(t, d)
			o.SkipOwnership = true
			check := track(t)
			r, err := Open(p, o)
			if r != nil {
				r.Close()
				t.Fatalf("opened: want %v", c.want)
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			check()
		})
	}
}

// linked builds a common dir c and a linked git dir w, and returns both.
func linked(t *testing.T) (c, w string) {
	d := tree(t)
	c, w = filepath.Join(d, "c"), filepath.Join(d, "c", "worktrees", "w")
	mkdirs(t, filepath.Join(c, "refs"), filepath.Join(c, "objects"), w)
	write(t, filepath.Join(w, "HEAD"), "ref: refs/heads/w\n")
	write(t, filepath.Join(w, "commondir"), "../..\n")
	return c, w
}

func TestLinkedFailures(t *testing.T) {
	huge := strings.Repeat("a", 200)
	longPath := strings.Repeat("a", maxPathBytes+1)
	cases := []struct {
		name  string
		setup func(t *testing.T, c, w string) Options
		want  error
	}{
		{"gitdir over bound", func(t *testing.T, c, w string) Options {
			write(t, filepath.Join(w, "gitdir"), huge)
			return Options{Limits: Limits{MaxSmallFile: 100}}
		}, packfile.ErrLimit},
		{"gitdir is a directory", func(t *testing.T, c, w string) Options {
			mkdirs(t, filepath.Join(w, "gitdir"))
			return Options{}
		}, ErrNotRepository},
		{"gitdir empty", func(t *testing.T, c, w string) Options {
			write(t, filepath.Join(w, "gitdir"), "\n")
			return Options{}
		}, ErrNotRepository},
		{"gitdir too long", func(t *testing.T, c, w string) Options {
			write(t, filepath.Join(w, "gitdir"), longPath)
			return Options{Limits: Limits{MaxSmallFile: 1 << 20}}
		}, packfile.ErrLimit},
		{"common dir chains", func(t *testing.T, c, w string) Options {
			write(t, filepath.Join(c, "commondir"), "x")
			return Options{}
		}, ErrUnsupported},
		{"common dir has no objects", func(t *testing.T, c, w string) Options {
			os.Remove(filepath.Join(c, "objects"))
			return Options{}
		}, ErrNotRepository},
		{"commondir names a missing dir", func(t *testing.T, c, w string) Options {
			write(t, filepath.Join(w, "commondir"), "../../nowhere\n")
			return Options{}
		}, ErrNotRepository},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w := linked(t)
			o := tc.setup(t, c, w)
			o.SkipOwnership = true
			check := track(t)
			r, err := Open(w, o)
			if r != nil {
				r.Close()
				t.Fatalf("opened: want %v", tc.want)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			check()
		})
	}
}

func TestObjectsAfterClose(t *testing.T) {
	r, err := Open(minimal(t), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if s, err := r.Objects(defaultOdbLimits()); err == nil {
		s.Close()
		t.Error("Objects on a closed Repository succeeded")
	}
	var z Repository
	if err := z.Close(); err != nil {
		t.Errorf("zero Close: %v", err)
	}
}

// An oversized file is refused from its Stat size: nothing is opened or read.
func TestReadSmallRefusesBeforeReading(t *testing.T) {
	d := tree(t)
	write(t, filepath.Join(d, "f"), "hello")
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	old := sys
	t.Cleanup(func() { sys = old })
	sys.open = func(*os.Root, string) (*os.File, error) { t.Fatal("opened an oversized file"); return nil, nil }
	sys.readAll = func(io.Reader) ([]byte, error) { t.Fatal("read an oversized file"); return nil, nil }
	if _, err := readSmall(root, "f", "f", 4); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("got %v", err)
	}
}

func TestObjectsAfterCloseMessage(t *testing.T) {
	r, err := Open(minimal(t), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := r.Objects(defaultOdbLimits()); err == nil || !strings.Contains(err.Error(), "closed Repository") {
		t.Errorf("got %v", err)
	}
}

// A UNC back-link is recorded as absent, not resolved, when isWindows.
func TestBackLinkUNCOnWindows(t *testing.T) {
	c, w := linked(t)
	_ = c
	write(t, filepath.Join(w, "gitdir"), "//host/share/wt/.git\n")
	defer func(v bool) { isWindows = v }(isWindows)
	isWindows = true
	r, err := Open(w, Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.GitFile != "" {
		t.Errorf("GitFile = %q", r.GitFile)
	}
}
