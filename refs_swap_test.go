package gitproto_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto"
)

// TestRefsDuringUpdateRef lists the refs while git updates one of them. git
// replaces a loose ref by rename, so a listing meets a ref that changed between
// two of its own system calls: it reads the ref again. No listing may fail, and
// each must hold the ref at one of the two values it takes.
func TestRefsDuringUpdateRef(t *testing.T) {
	f := newFixture(t)
	const name = "refs/heads/busy"
	git(t, f.Bare, "update-ref", name, f.Main)
	// No git to fall back on: the native reader answers, or the test fails.
	g := &gitproto.GitRepo{Dir: f.Bare, Git: filepath.Join(t.TempDir(), "no-such-git")}

	updates := 200
	if testing.Short() {
		updates = 40
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ids := [2]string{f.Topic, f.Main}
		for i := range updates {
			if out, err := exec.Command("git", "-C", f.Bare, "update-ref", name, ids[i%2]).CombinedOutput(); err != nil {
				t.Errorf("update-ref: %v: %s", err, out)
				return
			}
		}
	}()
	for lists := 0; ; lists++ {
		select {
		case <-done:
			t.Logf("%d listings during %d updates", lists, updates)
			return
		default:
		}
		refs, err := g.Refs(context.Background())
		if err != nil {
			<-done
			t.Fatalf("listing %d: %v", lists, err)
		}
		found := false
		for _, r := range refs {
			if r.Name == name {
				found = r.ID == f.Main || r.ID == f.Topic
			}
		}
		if !found {
			<-done
			t.Fatalf("listing %d: %s missing or at neither of its values: %v", lists, name, refs)
		}
	}
}
