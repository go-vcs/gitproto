package gitproto_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// The handle on a submodule work tree is opened beneath the parent's, and what
// comes back is checked to be the directory that was seen. Each failure of
// that step is an error, even when the call hands back a usable handle with it.

func TestWorktreeOpenRootFailureIsAnError(t *testing.T) {
	dir := submoduleRepo(t)
	gitproto.SeamOpenRoot(t, func(r *os.Root, p string) (*os.Root, error) {
		// a perfectly good handle comes with the error: only the error can refuse it
		sroot, err := r.OpenRoot(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sroot.Close() })
		return sroot, errors.New("injected open failure")
	})
	r := openTop(t, dir, repo.Options{SkipOwnership: true})
	wantErr(t, gitproto.OpenSubmodule(t, r, gitproto.WorktreeOptions{}, "mod"), "injected open failure")
}

func TestWorktreeOpenRepoFailureIsAnError(t *testing.T) {
	dir := submoduleRepo(t)
	gitproto.SeamOpenRepo(t, func(gitDir string, o repo.Options) (*repo.Repository, error) {
		sub, err := repo.Open(gitDir, o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sub.Close() })
		return sub, errors.New("injected repository failure")
	})
	r := openTop(t, dir, repo.Options{SkipOwnership: true})
	wantErr(t, gitproto.OpenSubmodule(t, r, gitproto.WorktreeOptions{}, "mod"), "injected repository failure")
}

func TestWorktreeMissingTopGitDirIsAnError(t *testing.T) {
	dir := submoduleRepo(t)
	err := gitproto.OpenSubmoduleOfMissingGitDir(t, dir, filepath.Join(t.TempDir(), "gone"), "mod")
	if err == nil {
		t.Fatal("a top repository without a git directory opened its submodule")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want not-exist", err)
	}
}

// A directory that cannot be listed is an error, never a clean walk. The
// listing is cut off after a few calls so that ignoring the error ends the test
// with a message instead of looping.
func TestWorktreeDirectoryReadErrorIsAnError(t *testing.T) {
	dir := wtRepo(t)
	calls := 0
	gitproto.SeamReadDir(t, func(f *os.File, n int) ([]fs.DirEntry, error) {
		if calls++; calls > 3 {
			t.Fatal("the listing was read again after it failed")
		}
		return nil, errors.New("injected listing failure")
	})
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	wantErr(t, err, "injected listing failure")
	if st != nil {
		t.Fatalf("a status came with the error: %+v", st)
	}
}

func TestWorktreeOpenRootOfAnotherDirectoryIsRefused(t *testing.T) {
	dir := submoduleRepo(t)
	other := t.TempDir()
	gitproto.SeamOpenRoot(t, func(r *os.Root, p string) (*os.Root, error) {
		return os.OpenRoot(other)
	})
	r := openTop(t, dir, repo.Options{SkipOwnership: true})
	wantErr(t, gitproto.OpenSubmodule(t, r, gitproto.WorktreeOptions{}, "mod"), "changed while it was opened")
}

func TestWorktreeOpenRootHandleThatCannotBeReadIsRefused(t *testing.T) {
	dir := submoduleRepo(t)
	gitproto.SeamOpenRoot(t, func(r *os.Root, p string) (*os.Root, error) {
		sroot, err := r.OpenRoot(p)
		if err != nil {
			t.Fatal(err)
		}
		sroot.Close() // its Stat now fails
		return sroot, nil
	})
	r := openTop(t, dir, repo.Options{SkipOwnership: true})
	wantErr(t, gitproto.OpenSubmodule(t, r, gitproto.WorktreeOptions{}, "mod"), "changed while it was opened")
}
