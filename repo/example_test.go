package repo_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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
	fmt.Println(len(refs), "refs")
	return &gitproto.Server{Repo: gr}, nil
}

func Example() {
	// A repository written by hand, so no git binary is needed: tmp/.git with
	// an empty object store, discovered from tmp/sub.
	tmp, err := os.MkdirTemp("", "gitproto-example-")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(tmp)
	for _, d := range []string{".git/objects", ".git/refs/heads", "sub"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			fmt.Println(err)
			return
		}
	}
	head := filepath.Join(tmp, ".git", "HEAD")
	if err := os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		fmt.Println(err)
		return
	}
	srv, err := serveFrom(context.Background(), filepath.Join(tmp, "sub"), tmp)
	fmt.Println(srv != nil, err)
	// Output:
	// 1 refs
	// true <nil>
}
