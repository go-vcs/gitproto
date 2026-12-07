package repo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Git-free tests of the safe.bareRepository=explicit rule and of the order
// shape-then-owner (setup.c), on hand-built trees.

const bareConfig = "[core]\n\trepositoryformatversion = 0\n\tbare = true\n"

// handGitDir makes a git directory at g; bare writes core.bare=true in it.
func handGitDir(t *testing.T, g string, bare bool) {
	t.Helper()
	write(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
	mkdir(t, filepath.Join(g, "refs"))
	mkdir(t, filepath.Join(g, "objects"))
	if bare {
		write(t, filepath.Join(g, "config"), bareConfig)
	}
}

func TestDiscoverBareExplicitIsGits(t *testing.T) {
	type row struct {
		name    string
		build   func(t *testing.T, w string) (start string)
		wantErr error
		bare    bool
	}
	rows := []row{
		{name: "a gitfile pointing to a bare repository (proj/.bare)", bare: true, build: func(t *testing.T, w string) string {
			handGitDir(t, filepath.Join(w, ".bare"), true)
			write(t, filepath.Join(w, ".git"), "gitdir: .bare\n")
			return w
		}},
		{name: "a .git directory with core.bare=true, from its parent", bare: true, build: func(t *testing.T, w string) string {
			handGitDir(t, filepath.Join(w, ".git"), true)
			return w
		}},
		{name: "a .git directory with core.bare=true, from inside it", bare: true, build: func(t *testing.T, w string) string {
			handGitDir(t, filepath.Join(w, ".git"), true)
			return filepath.Join(w, ".git", "refs")
		}},
		{name: "a bare repository named .git, started inside it", bare: true, build: func(t *testing.T, w string) string {
			handGitDir(t, filepath.Join(w, "p", ".git"), true)
			return filepath.Join(w, "p", ".git")
		}},
		{name: "a plain bare repository is refused", wantErr: ErrBare, build: func(t *testing.T, w string) string {
			handGitDir(t, filepath.Join(w, "b.git"), true)
			return filepath.Join(w, "b.git")
		}},
		{name: "a git directory not named .git is refused even if not bare", wantErr: ErrBare, build: func(t *testing.T, w string) string {
			handGitDir(t, filepath.Join(w, "r.git"), false)
			return filepath.Join(w, "r.git", "refs")
		}},
	}
	for _, rw := range rows {
		t.Run(rw.name, func(t *testing.T) {
			w := real(t, t.TempDir())
			start := rw.build(t, w)
			r, err := Discover(start, Options{Ceilings: []string{filepath.Dir(w)}})
			if rw.wantErr != nil {
				if !errors.Is(err, rw.wantErr) {
					t.Fatalf("got %v, want %v", err, rw.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if r.Bare != rw.bare {
				t.Fatalf("Bare %v", r.Bare)
			}
		})
	}
}

// An invalid `.git` directory is skipped whoever owns it (git tests
// is_git_directory before the owner); only a valid one is ErrUnsafe.
func TestDiscoverInvalidForeignGitDirIsSkipped(t *testing.T) {
	w := real(t, t.TempDir())
	handRepo(t, w)
	sub := mkdir(t, filepath.Join(w, "sub"))
	mkdir(t, filepath.Join(sub, ".git")) // empty: not a git directory
	host := hostPlatform()
	plat := host
	plat.owner = func(f *os.File, fi os.FileInfo) (string, error) {
		if strings.Contains(f.Name(), string(filepath.Separator)+"sub"+string(filepath.Separator)) {
			return "99999", nil
		}
		return host.owner(f, fi)
	}
	o := Options{Ceilings: []string{filepath.Dir(w)}}
	r, err := discover(sub, o, plat)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.GitDir != filepath.Join(w, ".git") {
		t.Fatalf("%+v", r)
	}

	// The same sub, now with a valid repository and the foreign owner: fatal.
	handRepo(t, sub)
	if _, err := discover(sub, o, plat); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("valid foreign repository: %v", err)
	}
	// And an explicit path is refused for its owner, valid or not.
	bad := mkdir(t, filepath.Join(sub, "bad"))
	mkdir(t, filepath.Join(bad, ".git"))
	if _, err := openWith(filepath.Join(bad, ".git"), o, plat, ""); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("explicit invalid foreign directory: %v", err)
	}
}

// A gitfile path keeps its trailing space (git strips only the line break).
func TestDiscoverGitfileTrailingSpace(t *testing.T) {
	w := real(t, t.TempDir())
	handGitDir(t, filepath.Join(w, "gd"), false)
	write(t, filepath.Join(w, "wt", ".git"), "gitdir: ../gd \n")
	o := Options{Ceilings: []string{filepath.Dir(w)}}
	if r, err := Discover(filepath.Join(w, "wt"), o); !errors.Is(err, ErrNotRepository) {
		if err == nil {
			r.Close() // or TempDir's cleanup fails on Windows
		}
		t.Fatalf("path with a trailing space, only `gd` exists: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // a name ending with a space cannot exist there
	}
	handGitDir(t, filepath.Join(w, "gd "), false)
	r, err := Discover(filepath.Join(w, "wt"), o)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.GitDir != filepath.Join(w, "gd ") {
		t.Fatalf("%q", r.GitDir)
	}
}

// F1: ErrBare is decided by POSITION; the candidate's own config, commondir
// and core.worktree cannot make a walk-found directory acceptable.
func TestDiscoverBareExplicitIgnoresOwnConfig(t *testing.T) {
	rows := []struct {
		name  string
		build func(t *testing.T, b string)
	}{
		{"control, no extra line", func(t *testing.T, b string) {}},
		{"core.bare=false", func(t *testing.T, b string) {
			write(t, filepath.Join(b, "config"), "[core]\n\tbare = false\n")
		}},
		{"commondir file", func(t *testing.T, b string) {
			handGitDir(t, filepath.Join(filepath.Dir(b), "c.git"), true)
			write(t, filepath.Join(b, "commondir"), "../c.git\n")
		}},
		{"core.worktree=../..", func(t *testing.T, b string) {
			write(t, filepath.Join(b, "config"), "[core]\n\tbare = false\n\tworktree = ../..\n")
		}},
	}
	for _, rw := range rows {
		for _, viaLink := range []bool{false, true} {
			t.Run(rw.name+map[bool]string{false: "", true: " via symlink"}[viaLink], func(t *testing.T) {
				w := real(t, t.TempDir())
				b := filepath.Join(w, "b.git")
				handGitDir(t, b, true)
				rw.build(t, b)
				start := b
				if viaLink {
					start = filepath.Join(w, "ln")
					if err := os.Symlink(b, start); err != nil {
						t.Skip(err)
					}
				}
				o := Options{Ceilings: []string{w}}
				if _, err := Discover(start, o); !errors.Is(err, ErrBare) {
					t.Fatalf("default: %v", err)
				}
				o.Bare = BareAll
				r, err := Discover(start, o)
				if err != nil {
					t.Fatalf("BareAll: %v", err)
				}
				r.Close()
			})
		}
	}
}
