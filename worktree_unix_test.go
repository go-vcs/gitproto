//go:build unix

package gitproto_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// denied removes every permission from p until the test ends. It skips when
// the permission bits do not bind (root).
func denied(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	old, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, old.Mode().Perm()) })
}

func mustFail(t *testing.T, dir string, opt gitproto.WorktreeOptions, want string) {
	t.Helper()
	_, err := wtCheck(t, dir, opt)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v does not say %q", err, want)
	}
}

func submoduleRepo(t *testing.T) string {
	t.Helper()
	dir := wtRepo(t)
	subsrc := wtRepo(t)
	git(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subsrc, "mod")
	git(t, dir, "commit", "-qam", "add submodule")
	return dir
}

func TestWorktreeUnreadableParent(t *testing.T) {
	dir := wtRepo(t)
	denied(t, filepath.Join(dir, "sub"), 0)
	mustFail(t, dir, gitproto.WorktreeOptions{}, "permission denied")
}

func TestWorktreeUnreadableFile(t *testing.T) {
	dir := wtRepo(t)
	denied(t, filepath.Join(dir, "a.txt"), 0)
	mustFail(t, dir, gitproto.WorktreeOptions{}, "permission denied")
}

func TestWorktreeFileOverBound(t *testing.T) {
	dir := wtRepo(t)
	mustFail(t, dir, gitproto.WorktreeOptions{MaxFileBytes: 3}, `"a.txt" is 6 bytes, over 3`)
}

func TestWorktreeSymlinkTargetOverBound(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.Symlink("a-long-target", filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "c")
	mustFail(t, dir, gitproto.WorktreeOptions{MaxFileBytes: 3}, `symlink "ln" target over 3 bytes`)
}

func TestWorktreeSubmoduleUnreadable(t *testing.T) {
	dir := submoduleRepo(t)
	denied(t, filepath.Join(dir, "mod"), 0)
	mustFail(t, dir, gitproto.WorktreeOptions{}, "permission denied")
}

func TestWorktreeSubmoduleGitUnreadable(t *testing.T) {
	dir := submoduleRepo(t)
	// readable but not searchable: the directory lists, its .git cannot be lstat-ed
	denied(t, filepath.Join(dir, "mod"), 0o400)
	mustFail(t, dir, gitproto.WorktreeOptions{}, "permission denied")
}

func TestWorktreeSubmoduleGarbageDotGit(t *testing.T) {
	dir := submoduleRepo(t)
	write(t, filepath.Join(dir, "mod", ".git"), "garbage\n")
	mustFail(t, dir, gitproto.WorktreeOptions{}, `submodule "mod"`)
}

func TestWorktreeSubmoduleTruncation(t *testing.T) {
	dir := submoduleRepo(t)
	write(t, filepath.Join(dir, "mod", "a.txt"), "x\n")
	write(t, filepath.Join(dir, "mod", "z1"), "1")
	write(t, filepath.Join(dir, "mod", "z2"), "2")
	write(t, filepath.Join(dir, "top1"), "1")
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxDifferences: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Truncated || len(st.Differences) != 1 {
		t.Fatalf("truncated=%v differences=%v", st.Truncated, st.Differences)
	}
}

func TestWorktreeUnreadableUntrackedDir(t *testing.T) {
	dir := wtRepo(t)
	if err := os.Mkdir(filepath.Join(dir, "untr"), 0o755); err != nil {
		t.Fatal(err)
	}
	denied(t, filepath.Join(dir, "untr"), 0)
	mustFail(t, dir, gitproto.WorktreeOptions{}, "permission denied")
}

func TestWorktreeWalkBound(t *testing.T) {
	dir := wtRepo(t)
	mustFail(t, dir, gitproto.WorktreeOptions{MaxWalk: 1}, "more than 1 directory entries")
}

func TestWorktreeCancelledInWalk(t *testing.T) {
	dir := wtRepo(t)
	for _, n := range []string{"u1", "u2", "u3"} {
		write(t, filepath.Join(dir, n), n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opt := gitproto.WorktreeOptions{IgnoreUntracked: func(string) bool { cancel(); return true }}
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := gitproto.CheckWorktree(ctx, r, opt); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("error %v", err)
	}
}

func TestWorktreeDiskPathTooLong(t *testing.T) {
	dir := wtRepo(t)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	name := strings.Repeat("d", 255)
	cur := root
	for i := 0; i < 17; i++ {
		if err := cur.Mkdir(name, 0o755); err != nil {
			t.Fatal(err)
		}
		next, err := cur.OpenRoot(name)
		if err != nil {
			t.Fatal(err)
		}
		if cur != root {
			defer cur.Close()
		}
		cur = next
	}
	defer cur.Close()
	mustFail(t, dir, gitproto.WorktreeOptions{}, "path of more than 4096 bytes on disk")
}
