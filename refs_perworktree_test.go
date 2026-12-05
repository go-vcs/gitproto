package gitproto_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// A shared ref named like a per-worktree directory (refs/bisect as a file in
// the common directory) does not hide the linked worktree's own refs/bisect/
// directory: git lists both, and so does the reader.
func TestSharedFileDoesNotHideWorktreeDirectory(t *testing.T) {
	f := newFixture(t)
	wtPath := filepath.Join(t.TempDir(), "wt")
	git(t, f.Work, "worktree", "add", "-q", "-b", "wtbranch", wtPath, "topic")
	for _, n := range []string{"refs/bisect/bad", "refs/worktree/mine", "refs/rewritten/x"} {
		git(t, wtPath, "update-ref", n, f.Main)
	}
	// The main worktree does not see the linked one's bisect refs, so git
	// allows a shared ref of the same name as the directory.
	for _, n := range []string{"refs/bisect", "refs/worktree", "refs/rewritten"} {
		git(t, f.Work, "update-ref", n, f.Topic)
	}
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
		got, err := gitproto.NewGitRepo(r).Refs(context.Background())
		r.Close()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v (%v)\nwant %+v", name, got, err, want)
		}
		if name == "linked worktree" {
			seen := map[string]bool{}
			for _, x := range got {
				seen[x.Name] = true
			}
			for _, n := range []string{"refs/bisect", "refs/bisect/bad", "refs/worktree", "refs/worktree/mine", "refs/rewritten", "refs/rewritten/x"} {
				if !seen[n] {
					t.Errorf("%s: %s not listed", name, n)
				}
			}
		}
	}
}
