package gitproto_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// subRepo returns a repository with one commit holding a.txt, to be added as a
// submodule.
func subRepo(t *testing.T) string {
	t.Helper()
	return wtRepo(t)
}

// Layouts where the top git directory lies outside the top work tree: its
// modules/ must still be reachable for every submodule, at any depth.

func TestWorktreeSeparateGitDirSubmodule(t *testing.T) {
	c := subRepo(t)
	base := t.TempDir()
	wt, gd := filepath.Join(base, "wt"), filepath.Join(base, "gd")
	git(t, base, "init", "-q", "--separate-git-dir", gd, wt)
	write(t, filepath.Join(wt, "f.txt"), "f")
	git(t, wt, "add", "f.txt")
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "sub")
	git(t, wt, "commit", "-qm", "top")
	if _, err := os.Stat(filepath.Join(gd, "modules", "sub")); err != nil {
		t.Fatalf("git dir of the submodule is not under the top git dir: %v", err)
	}
	st, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("separate git dir with a submodule: %v %+v", err, st)
	}
	write(t, filepath.Join(wt, "sub", "a.txt"), "changed")
	st, err = wtCheck(t, wt, gitproto.WorktreeOptions{})
	if err != nil || st.Clean() || st.Differences[0].Path != "sub/a.txt" {
		t.Fatalf("a modified submodule file: %v %+v", err, st)
	}
}

func TestWorktreeSeparateGitDirNestedSubmodules(t *testing.T) {
	c := subRepo(t)
	b := wtRepo(t)
	git(t, b, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "inner")
	git(t, b, "commit", "-qam", "add inner")
	base := t.TempDir()
	wt, gd := filepath.Join(base, "wt"), filepath.Join(base, "gd")
	git(t, base, "init", "-q", "--separate-git-dir", gd, wt)
	write(t, filepath.Join(wt, "f.txt"), "f")
	git(t, wt, "add", "f.txt")
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "add", "-q", b, "outer")
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "-q")
	git(t, wt, "commit", "-qm", "top")
	if _, err := os.Stat(filepath.Join(gd, "modules", "outer", "modules", "inner")); err != nil {
		t.Fatalf("not git's nested layout: %v", err)
	}
	st, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("separate git dir with nested submodules: %v %+v", err, st)
	}
	write(t, filepath.Join(wt, "outer", "inner", "a.txt"), "changed")
	st, err = wtCheck(t, wt, gitproto.WorktreeOptions{})
	if err != nil || st.Clean() || st.Differences[0].Path != "outer/inner/a.txt" {
		t.Fatalf("a modified innermost file: %v %+v", err, st)
	}
}

func TestWorktreeLinkedWorktreeSubmodule(t *testing.T) {
	c := subRepo(t)
	main := wtRepo(t)
	git(t, main, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "mod")
	git(t, main, "commit", "-qam", "add mod")
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, main, "worktree", "add", "-q", "--detach", linked)
	git(t, linked, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "-q")
	if _, err := os.Stat(filepath.Join(linked, "mod", ".git")); err != nil {
		t.Fatalf("submodule not initialised in the linked worktree: %v", err)
	}
	st, err := wtCheck(t, linked, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("linked worktree with a submodule: %v %+v", err, st)
	}
	write(t, filepath.Join(linked, "mod", "a.txt"), "changed")
	st, err = wtCheck(t, linked, gitproto.WorktreeOptions{})
	if err != nil || st.Clean() || st.Differences[0].Path != "mod/a.txt" {
		t.Fatalf("a modified submodule file: %v %+v", err, st)
	}
}

// A submodule git directory that is neither inside the work tree nor under the
// top git directory is refused, whatever the layout of the top.
func TestWorktreeSeparateGitDirRefusesAGitDirElsewhere(t *testing.T) {
	c := subRepo(t)
	base := t.TempDir()
	wt, gd := filepath.Join(base, "wt"), filepath.Join(base, "gd")
	git(t, base, "init", "-q", "--separate-git-dir", gd, wt)
	write(t, filepath.Join(wt, "f.txt"), "f")
	git(t, wt, "add", "f.txt")
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "sub")
	git(t, wt, "commit", "-qm", "top")
	// move the submodule git directory beside both, and point the gitfile at it
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.Rename(filepath.Join(gd, "modules", "sub"), elsewhere); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(wt, "sub", ".git"), "gitdir: "+elsewhere+"\n")
	_, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if !errors.Is(err, repo.ErrConfined) {
		t.Fatalf("a git directory outside both the work tree and the git dir: %v", err)
	}
}

// separateTop is a top repository with its git directory outside its work tree
// and one submodule, "sub", whose gitfile names a directory of gd/modules.
func separateTop(t *testing.T) (wt, gd string) {
	t.Helper()
	c := subRepo(t)
	base := t.TempDir()
	wt, gd = filepath.Join(base, "wt"), filepath.Join(base, "gd")
	git(t, base, "init", "-q", "--separate-git-dir", gd, wt)
	write(t, filepath.Join(wt, "f.txt"), "f")
	git(t, wt, "add", "f.txt")
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "sub")
	git(t, wt, "commit", "-qm", "top")
	return wt, gd
}

// The gitfile read for the narrower confinement is bounded: one of an unusual
// size is refused.
func TestWorktreeSeparateGitDirRefusesALargeGitfile(t *testing.T) {
	wt, _ := separateTop(t)
	gitfile := filepath.Join(wt, "sub", ".git")
	b, err := os.ReadFile(gitfile)
	if err != nil {
		t.Fatal(err)
	}
	write(t, gitfile, string(b)+strings.Repeat("\n", 5000))
	_, err = wtCheck(t, wt, gitproto.WorktreeOptions{})
	if !errors.Is(err, repo.ErrConfined) {
		t.Fatalf("a 5000 byte gitfile: %v", err)
	}
}
