package repo

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestDiscoverBareExplicitAgainstGit compares the default policy with
// `git -c safe.bareRepository=explicit rev-parse` on the layouts that matter.
func TestDiscoverBareExplicitAgainstGit(t *testing.T) {
	needGit(t)
	rows := []struct {
		name  string
		build func(t *testing.T, w string) string
	}{
		{"gitfile to a bare repository (proj/.bare)", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, ".bare"), "--bare")
			write(t, filepath.Join(w, ".git"), "gitdir: .bare\n")
			return w
		}},
		{"the same, started below", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, ".bare"), "--bare")
			write(t, filepath.Join(w, ".git"), "gitdir: .bare\n")
			return mkdir(t, filepath.Join(w, "x", "y"))
		}},
		{".git directory with core.bare=true, from its parent", func(t *testing.T, w string) string {
			mkRepo(t, w)
			mustGit(t, w, "config", "core.bare", "true")
			return w
		}},
		{".git directory with core.bare=true, from inside", func(t *testing.T, w string) string {
			mkRepo(t, w)
			mustGit(t, w, "config", "core.bare", "true")
			return filepath.Join(w, ".git", "objects")
		}},
		{"bare repository named .git, started inside", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, ".git"), "--bare")
			return filepath.Join(w, ".git")
		}},
		{"plain bare repository, started inside (refused)", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			return filepath.Join(w, "b.git")
		}},
		{"non-bare git dir not named .git, started inside (refused)", func(t *testing.T, w string) string {
			mkRepo(t, w)
			return filepath.Join(w, ".git", "refs")
		}},
		{"inside main/.git/worktrees/wt (implicit by path)", func(t *testing.T, w string) string {
			main := filepath.Join(w, "main")
			mkRepo(t, main)
			mustGit(t, main, "-c", "user.name=a", "-c", "user.email=a@b", "commit", "--allow-empty", "-m", "x")
			mustGit(t, main, "worktree", "add", "--detach", filepath.Join(w, "wt"))
			return filepath.Join(main, ".git", "worktrees", "wt")
		}},
		{"inside main/.git/modules/x (implicit by path)", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "main"))
			mkRepo(t, filepath.Join(w, "main", ".git", "modules", "x"), "--bare")
			return filepath.Join(w, "main", ".git", "modules", "x")
		}},
		{"F1 control: bare repo b.git, no config line", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			return filepath.Join(w, "b.git")
		}},
		{"F1 core.bare=false in b.git", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			mustGit(t, filepath.Join(w, "b.git"), "config", "--file", "config", "core.bare", "false")
			return filepath.Join(w, "b.git")
		}},
		{"F1 commondir file in b.git", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			mkRepo(t, filepath.Join(w, "c.git"), "--bare")
			write(t, filepath.Join(w, "b.git", "commondir"), "../c.git\n")
			return filepath.Join(w, "b.git")
		}},
		{"F1 core.worktree=../.. in b.git", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			mustGit(t, filepath.Join(w, "b.git"), "config", "--file", "config", "core.worktree", "../..")
			return filepath.Join(w, "b.git")
		}},
		{"F1 started through a symlink to b.git", func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			if err := os.Symlink(filepath.Join(w, "b.git"), filepath.Join(w, "ln")); err != nil {
				t.Skip(err)
			}
			return filepath.Join(w, "ln")
		}},
	}
	for _, rw := range rows {
		t.Run(rw.name, func(t *testing.T) {
			w := real(t, t.TempDir())
			ceil := filepath.Dir(w)
			start := rw.build(t, w)
			gd, gerr := gitIn(t, start, ceil, "-c", "safe.bareRepository=explicit", "rev-parse", "--absolute-git-dir")
			r, err := Discover(start, Options{Ceilings: []string{ceil}})
			if gerr != nil {
				if !errors.Is(err, ErrBare) {
					t.Fatalf("git refused; we: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("git found %s; we: %v", gd, err)
			}
			defer r.Close()
			if r.GitDir != gd {
				t.Fatalf("GitDir %s, git %s", r.GitDir, gd)
			}
		})
	}
}

// A gitfile with a trailing space, against git, with the trimmed target present.
func TestGitfileTrailingSpaceAgainstGit(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, filepath.Join(w, "gd"), "--bare")
	write(t, filepath.Join(w, "wt", ".git"), "gitdir: ../gd \n")
	if _, err := gitIn(t, filepath.Join(w, "wt"), filepath.Dir(w), "rev-parse", "--absolute-git-dir"); err == nil {
		t.Skip("git accepted a trailing space")
	}
	if r, err := Discover(filepath.Join(w, "wt"), Options{Ceilings: []string{filepath.Dir(w)}}); !errors.Is(err, ErrNotRepository) {
		if err == nil {
			r.Close() // or TempDir's cleanup fails on Windows
		}
		t.Fatalf("git refused, we: %v", err)
	}
}
