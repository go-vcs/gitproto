package gitproto

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	grepo "github.com/go-vcs/gitproto/repo"
)

// packInfo reads objects/pack through the repository's handle when there is
// one, by path otherwise, and fails when the directory is not a git directory
// (the refusal bookkeeping then keeps nothing).
func TestPackInfoSources(t *testing.T) {
	dir, _, _ := realRepo(t)
	gitDir := filepath.Join(dir, ".git")
	want, err := os.Stat(filepath.Join(gitDir, "objects", "pack"))
	if err != nil {
		t.Fatal(err)
	}

	byPath := &storeHolder{g: &GitRepo{Dir: gitDir}}
	fi, err := byPath.packInfo()
	if err != nil || !os.SameFile(fi, want) {
		t.Fatalf("packInfo by path = %v, %v; want objects/pack", fi, err)
	}

	r, err := grepo.Open(gitDir, grepo.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// The handle answers where the path could not: the objects directory is
	// moved away after the open (not possible on Windows, where it is held).
	if runtime.GOOS != "windows" {
		if err := os.Rename(filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "objects.moved")); err != nil {
			t.Fatal(err)
		}
	}
	byRepo := &storeHolder{g: &GitRepo{Dir: t.TempDir(), Repo: r}, r: r}
	fi, err = byRepo.packInfo()
	if err != nil || !os.SameFile(fi, want) {
		t.Fatalf("packInfo by repository = %v, %v; want objects/pack", fi, err)
	}

	// A "pack" directory in the working directory is what a path left empty by
	// the failed lookup would stat: the error must come first.
	here := t.TempDir()
	if err := os.Mkdir(filepath.Join(here, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(here)
	notGit := &storeHolder{g: &GitRepo{Dir: t.TempDir()}}
	if fi, err := notGit.packInfo(); err == nil {
		t.Fatalf("packInfo of a directory that is not a repository = %v, nil; want an error", fi)
	}
}
