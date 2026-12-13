package repo_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/repo"
)

// serveFrom discovers the repository containing dir and reads its refs. The
// README quotes this function verbatim.
func serveFrom(ctx context.Context, dir, tenantDir string) (*gitproto.Server, error) {
	// Walk up from dir, as git does from its working directory. For a path
	// you trust to be a git directory: repo.Open("/srv/git/x.git", repo.Options{})
	r, err := repo.Discover(dir, repo.Options{Confine: tenantDir})
	if err != nil {
		var nf *repo.NotFoundError // Start, StoppedAt, Reason
		if errors.As(err, &nf) {
			return nil, fmt.Errorf("no repository above %s: %s", nf.Start, nf.Reason)
		}
		return nil, err
	}
	defer r.Close()

	gr := gitproto.NewGitRepo(r) // refs are read through r, not by path
	refs, err := gr.Refs(ctx)    // HEAD, loose and packed refs, linked worktrees too
	if err != nil {
		return nil, err
	}
	st, err := r.Objects(odb.Limits{}) // object store on the handle Open validated
	if err != nil {
		return nil, err
	}
	defer st.Close()
	_ = refs // a real server would log or cache them
	return &gitproto.Server{Repo: gr}, nil
}

// writeRepo writes by hand tmp/.git (an empty object store, an unborn HEAD and
// a config) and tmp/sub; TestNoGitBinary runs it with git off the PATH.
func writeRepo(tmp string) error {
	for _, d := range []string{".git/objects", ".git/refs/heads", "sub"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			return err
		}
	}
	files := map[string]string{
		".git/HEAD":   "ref: refs/heads/main\n",
		".git/config": "[core]\n\trepositoryformatversion = 0\n\tbare = false\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func TestNoGitBinary(t *testing.T) {
	tmp := t.TempDir()
	if err := writeRepo(tmp); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	sub := filepath.Join(tmp, "sub")
	if _, err := serveFrom(context.Background(), sub, tmp); err != nil {
		t.Fatalf("serveFrom without git: %v", err)
	}
	r, err := repo.Discover(sub, repo.Options{Confine: tmp})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := gitproto.NewGitRepo(r).Refs(context.Background())
	if err != nil || len(refs) != 1 {
		t.Fatalf("refs = %d, err = %v; want the unborn HEAD only", len(refs), err)
	}
}

func Example() {
	// A repository written by hand: discovered and read in Go, with no git
	// process. Its one ref is the unborn HEAD.
	tmp, err := os.MkdirTemp("", "gitproto-example-")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(tmp)
	if err := writeRepo(tmp); err != nil {
		fmt.Println(err)
		return
	}
	// The example has no *testing.T to set the environment through, so it
	// empties PATH itself, as TestNoGitBinary does: a git process cannot start.
	oldPath, hadPath := os.LookupEnv("PATH")
	os.Setenv("PATH", "")
	defer func() {
		if hadPath {
			os.Setenv("PATH", oldPath)
		} else {
			os.Unsetenv("PATH")
		}
	}()
	srv, err := serveFrom(context.Background(), filepath.Join(tmp, "sub"), tmp)
	fmt.Println(srv != nil, err)
	// Output:
	// true <nil>
}
