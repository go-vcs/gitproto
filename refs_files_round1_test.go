package gitproto_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// A shared ref named exactly refs/worktree, refs/bisect or refs/rewritten is a
// FILE: git's is_per_worktree_ref matches "refs/worktree/" with its slash, so
// the linked worktree lists it like the main one. for-each-ref is the oracle.
func TestSharedRefNamedLikeAPerWorktreeDirIsListed(t *testing.T) {
	f := newFixture(t)
	for _, n := range []string{"refs/worktree", "refs/bisect", "refs/rewritten"} {
		git(t, f.Work, "update-ref", n, f.Main)
	}
	wtPath := filepath.Join(t.TempDir(), "wt")
	git(t, f.Work, "worktree", "add", "-q", "-b", "wtbranch", wtPath, "topic")
	for name, gitDir := range map[string]string{
		"linked worktree": git(t, wtPath, "rev-parse", "--absolute-git-dir"),
		"main worktree":   filepath.Join(f.Work, ".git"),
	} {
		want, err := (&gitproto.GitRepo{Dir: gitDir, NoNativeRefs: true}).Refs(context.Background())
		if err != nil {
			t.Fatalf("%s: git: %v", name, err)
		}
		r, err := repo.Open(gitDir, repo.Options{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		g := gitproto.NewGitRepo(r)
		if got, err := g.Refs(context.Background()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v (%v)\nwant %+v", name, got, err, want)
		}
		g.Git = deadGit(t.TempDir()) // read natively, or fail
		got, err := g.RefsUnpeeled(context.Background())
		r.Close()
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s without git: %d refs, %v; want %d", name, len(got), err, len(want))
		}
		seen := map[string]bool{}
		for _, x := range got {
			seen[x.Name] = true
		}
		for _, n := range []string{"refs/worktree", "refs/bisect", "refs/rewritten"} {
			if !seen[n] {
				t.Errorf("%s: %s not listed", name, n)
			}
		}
	}
}

// A config over the reader's bound is not a repository to refuse: git serves
// it, and so does Refs (through git), as does the command (ConfigBeyondReader
// is what it asks).
func TestConfigOverTheBoundFallsBackToGit(t *testing.T) {
	f := newFixture(t)
	bare := bareClone(t, f, "bigconfig.git")
	cfg := filepath.Join(bare, "config")
	old, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(old, []byte("# "+strings.Repeat("x", 2<<20)+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	want, err := (&gitproto.GitRepo{Dir: bare, NoNativeRefs: true}).Refs(context.Background())
	if err != nil || len(want) == 0 {
		t.Fatalf("git: %d refs, %v", len(want), err)
	}
	got, err := (&gitproto.GitRepo{Dir: bare}).Refs(context.Background())
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Dir only: %v\n got %+v\nwant %+v", err, got, want)
	}
	_, err = repo.Open(bare, repo.Options{})
	if err == nil || !gitproto.ConfigBeyondReader(err) {
		t.Errorf("Open: %v, want a refusal ConfigBeyondReader accepts", err)
	}
	if gitproto.ConfigBeyondReader(nil) {
		t.Error("ConfigBeyondReader(nil)")
	}
}
