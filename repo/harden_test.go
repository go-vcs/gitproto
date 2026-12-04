//go:build unix

package repo

import (
	"path/filepath"
	"testing"
)

// A repository that has a work tree is not bare, whatever core.bare says.
func TestBareFalseWithWorkTree(t *testing.T) {
	d := minimal(t) // r.git: bare by name
	wt := filepath.Join(filepath.Dir(d), "wt")
	mkdirs(t, wt)
	r, err := Open(d, Options{SkipOwnership: true, WorkTree: wt})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Bare || r.WorkTree != wt {
		t.Errorf("Bare=%v WorkTree=%q", r.Bare, r.WorkTree)
	}
	write(t, filepath.Join(d, "config"), "[core]\n\tbare = true\n")
	r2, err := Open(d, Options{SkipOwnership: true, WorkTree: wt})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if r2.Bare {
		t.Error("core.bare = true with a work tree named")
	}
}

// Opened through its work tree's .git file, a linked worktree's WorkTree is
// that file's directory.
func TestGitfileWorkTree(t *testing.T) {
	c, w := linked(t)
	wt := filepath.Join(filepath.Dir(c), "wt")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+w+"\n")
	r, err := Open(filepath.Join(wt, ".git"), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.WorkTree != wt || r.Bare || !r.Linked {
		t.Errorf("WorkTree=%q Bare=%v Linked=%v", r.WorkTree, r.Bare, r.Linked)
	}
}

// Path refuses what could leave the git directory.
func TestPathRefusesDotDot(t *testing.T) {
	r, err := Open(minimal(t), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, n := range []string{"..", "../x", "a/../../x", "a/..", "x\x00y"} {
		if p := r.Path(n); p != "" {
			t.Errorf("Path(%q) = %q", n, p)
		}
	}
	if p := r.Path("refs/heads/main"); p == "" {
		t.Error("Path(refs/heads/main) refused")
	}
}
