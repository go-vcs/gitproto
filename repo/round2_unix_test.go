//go:build unix

package repo

import (
	"os"
	"path/filepath"
	"testing"
)

func bareDirs(t *testing.T, g string) {
	t.Helper()
	write(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
	mkdirs(t, filepath.Join(g, "refs"), filepath.Join(g, "objects"))
}

// A `..` that follows a symlink applies to where the link leads, as in git
// (and in the kernel), not to the link's own directory: s -> ../deep/x makes
// `s/..` the directory deep. A lexical clean would give the link's parent.
func TestDotDotAfterSymlink(t *testing.T) {
	t.Run("gitfile", func(t *testing.T) {
		d := tree(t)
		want := filepath.Join(d, "deep", "m", ".git")
		bareDirs(t, want)
		mkdirs(t, filepath.Join(d, "deep", "x"), filepath.Join(d, "w", "wt"))
		if err := os.Symlink("../deep/x", filepath.Join(d, "w", "s")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(d, "w", "wt", ".git"), "gitdir: ../s/../m/.git\n")
		r, err := Open(filepath.Join(d, "w", "wt", ".git"), Options{SkipOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if r.GitDir != want {
			t.Errorf("GitDir %q, want %q", r.GitDir, want)
		}
	})
	t.Run("commondir", func(t *testing.T) {
		d := tree(t)
		common := filepath.Join(d, "deep", "cm")
		bareDirs(t, common)
		mkdirs(t, filepath.Join(d, "deep", "x"))
		gd := filepath.Join(d, "w", "gd")
		bareDirs(t, gd)
		if err := os.Symlink("../deep/x", filepath.Join(d, "w", "s")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(gd, "commondir"), "../s/../cm\n")
		r, err := Open(gd, Options{SkipOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if r.CommonDir != common {
			t.Errorf("CommonDir %q, want %q", r.CommonDir, common)
		}
	})
	t.Run("core.worktree", func(t *testing.T) {
		d := tree(t)
		g := filepath.Join(d, "g", ".git")
		bareDirs(t, g)
		mkdirs(t, filepath.Join(d, "deep", "x"))
		if err := os.Symlink("../../deep/x", filepath.Join(g, "s")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(g, "config"), "[core]\n\tworktree = s/..\n")
		r, err := Open(g, Options{SkipOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if want := filepath.Join(d, "deep"); r.WorkTree != want {
			t.Errorf("WorkTree %q, want %q", r.WorkTree, want)
		}
	})
}

// When wt2/.git is a symlink to a gitfile kept elsewhere, the work tree is
// wt2, the directory of the path the caller gave (git: --show-toplevel).
func TestGitfileSymlinkWorkTree(t *testing.T) {
	c, w := linked(t)
	d := filepath.Dir(c)
	write(t, filepath.Join(d, "elsewhere", "gf"), "gitdir: "+w+"\n")
	wt2 := filepath.Join(d, "wt2")
	mkdirs(t, wt2)
	if err := os.Symlink("../elsewhere/gf", filepath.Join(wt2, ".git")); err != nil {
		t.Fatal(err)
	}
	r, err := Open(filepath.Join(wt2, ".git"), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.WorkTree != wt2 {
		t.Errorf("WorkTree %q, want %q", r.WorkTree, wt2)
	}
}

// The work tree of a linked worktree opened through its gitfile is resolved
// on disk, and a failure to resolve it is an error.
func TestGitfileWorkTreeEvalFails(t *testing.T) {
	c, w := linked(t)
	wt := filepath.Join(filepath.Dir(c), "wt")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+w+"\n")
	base := sys
	defer func() { sys = base }()
	boom := os.ErrPermission
	sys.eval = func(p string) (string, error) {
		if p == wt {
			return "", boom
		}
		return base.eval(p)
	}
	if r, err := Open(filepath.Join(wt, ".git"), Options{SkipOwnership: true}); err == nil {
		r.Close()
		t.Fatal("opened although the work tree could not be resolved")
	}
}
