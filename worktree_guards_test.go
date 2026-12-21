// SPDX-License-Identifier: BSD-3-Clause

package gitproto_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// The tests here pin, one by one, the guards of worktree.go that another guard
// would otherwise answer for: each asserts the guard's own message or its own
// effect, since an error that is merely non-nil lets a deleted guard hide
// behind a later one.

func setIndex(t *testing.T, dir string, es []rawEnt) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), rawIndex(t, es), 0o644); err != nil {
		t.Fatal(err)
	}
}

// emptyHead is a repository whose HEAD commits the empty tree.
func emptyHead(t *testing.T) string {
	t.Helper()
	dir := newEmptyRepo(t)
	commitRoot(t, dir, putObj(t, dir, "tree", nil))
	return dir
}

// noPerm makes dir unusable and restores it when the test ends. It skips where
// permissions do not bind (root, Windows).
func noPerm(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions do not bind here")
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestWorktreeGuardMessages(t *testing.T) {
	const ident = "author a <a@b> 1 +0000\ncommitter a <a@b> 1 +0000\n"
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  string
	}{
		{"a branch that cannot be read", func(t *testing.T, dir string) {
			p := filepath.Join(dir, ".git", "refs", "heads", "main")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}, "worktree: reading refs/heads/main:"},
		{"the commit parser refuses first", func(t *testing.T, dir string) {
			c := "tree " + missingID + "\nauthor a <a@b> 01 +0000\ncommitter a <a@b> 1 +0000\n\nx\n"
			setBranch(t, dir, putObj(t, dir, "commit", []byte(c))+"\n")
		}, "commit: missing or malformed author line"},
		{"the commit decoder refuses what the parser lets by", func(t *testing.T, dir string) {
			c := "tree " + missingID + "\n" + ident + "x\x00y z\n\nx\n"
			setBranch(t, dir, putObj(t, dir, "commit", []byte(c))+"\n")
		}, "NUL in the header"},
		{"alternates", func(t *testing.T, dir string) {
			other := newEmptyRepo(t)
			write(t, filepath.Join(dir, ".git", "objects", "info", "alternates"), filepath.Join(other, ".git", "objects")+"\n")
		}, "worktree: object store:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := emptyHead(t)
			c.setup(t, dir)
			_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
			wantErr(t, err, c.want)
		})
	}
}

// The work tree directory may vanish between opening the repository and
// reading it; that is an error, not an empty tree.
func TestWorktreeWorkTreeVanishes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows refuses to remove a directory that the open repository holds")
	}
	dir := emptyHead(t)
	wt := filepath.Join(t.TempDir(), "wt")
	if err := os.Mkdir(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: wt, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.Remove(wt); err != nil {
		t.Fatal(err)
	}
	_, err = gitproto.CheckWorktree(context.Background(), r, gitproto.WorktreeOptions{})
	wantErr(t, err, "gitproto: worktree:")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%v is not a does-not-exist error", err)
	}
}

// Once the list of differences is full nothing more is read: not the rest of the
// index (a later file over the size bound would be an error) and not the rest of
// a directory batch (the ignore callback would be asked about paths that cannot
// be listed anyway).
func TestWorktreeStopsWhenTruncated(t *testing.T) {
	t.Run("index", func(t *testing.T) {
		dir := emptyHead(t)
		blob := putObj(t, dir, "blob", []byte("1"))
		setIndex(t, dir, []rawEnt{{0o100644, blob, "a"}, {0o100644, blob, "b"}})
		write(t, filepath.Join(dir, "b"), strings.Repeat("x", 100))
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxDifferences: 1, MaxFileBytes: 10})
		if err != nil {
			t.Fatalf("read on past a full list: %v", err)
		}
		if !st.Truncated || len(st.Differences) != 1 {
			t.Fatalf("%+v", st)
		}
	})
	t.Run("directory", func(t *testing.T) {
		dir := emptyHead(t)
		for _, n := range []string{"u1", "u2", "u3", "u4"} {
			write(t, filepath.Join(dir, n), "x")
		}
		asked := 0
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxDifferences: 1, IgnoreUntracked: func(string) bool {
			asked++
			return false
		}})
		if err != nil || !st.Truncated {
			t.Fatalf("%v %+v", err, st)
		}
		if asked != 2 { // one that fits, one that overflows; the other two are not looked at
			t.Fatalf("the ignore callback was asked about %d paths, want 2", asked)
		}
	})
}

// A tracked file whose parent directory is absent is a difference, not an error;
// one whose parent cannot be read is an error, not a difference.
func TestWorktreeParents(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		dir := emptyHead(t)
		setIndex(t, dir, []rawEnt{{0o100644, putObj(t, dir, "blob", []byte("1")), "x/y"}})
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range st.Differences {
			if d.Kind == gitproto.DiffType && strings.Contains(d.Detail, "a parent is missing") {
				return
			}
		}
		t.Fatalf("no difference for the missing parent: %+v", st.Differences)
	})
	t.Run("unreadable parent of the parent", func(t *testing.T) {
		dir := emptyHead(t)
		if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		setIndex(t, dir, []rawEnt{{0o100644, putObj(t, dir, "blob", []byte("1")), "d/e/f"}})
		noPerm(t, filepath.Join(dir, "d"), 0)
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "worktree: ")
		wantErr(t, err, "permission denied")
	})
	t.Run("unreadable parent", func(t *testing.T) {
		dir := emptyHead(t)
		if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		setIndex(t, dir, []rawEnt{{0o100644, putObj(t, dir, "blob", []byte("1")), "d/f"}})
		noPerm(t, filepath.Join(dir, "d"), 0)
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "worktree: ")
		wantErr(t, err, "permission denied")
	})
}

// A regular file where the index tracks a symlink is a difference even when its
// bytes are the link's target text (so the same blob).
func TestWorktreeFileInPlaceOfSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	dir := wtRepo(t)
	if err := os.Remove(filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ln"), []byte("a.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	wantKinds(t, st, err, map[string]gitproto.DiffKind{"ln": gitproto.DiffType})
	if !strings.Contains(st.Differences[0].Detail, "a file where a symlink is tracked") {
		t.Fatalf("%+v", st.Differences)
	}
}

// gitlinkRepo tracks a gitlink "sm" in the tree and in the index.
func gitlinkRepo(t *testing.T) string {
	t.Helper()
	dir := newEmptyRepo(t)
	commitRoot(t, dir, putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"160000", "sm", missingID}})))
	setIndex(t, dir, []rawEnt{{0o160000, missingID, "sm"}})
	return dir
}

// subFile puts one file in the directory of the gitlink.
func subFile(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, "sm"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "sm", "x"), "x")
}

func TestWorktreeGitlinkGuards(t *testing.T) {
	t.Run("an empty directory is an uninitialised submodule", func(t *testing.T) {
		dir := gitlinkRepo(t)
		if err := os.Mkdir(filepath.Join(dir, "sm"), 0o755); err != nil {
			t.Fatal(err)
		}
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if err != nil || !st.Clean() {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("a file is not a submodule", func(t *testing.T) {
		dir := gitlinkRepo(t)
		write(t, filepath.Join(dir, "sm"), "x")
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantKinds(t, st, err, map[string]gitproto.DiffKind{"sm": gitproto.DiffType})
		if !strings.Contains(st.Differences[0].Detail, "a submodule is not a directory") {
			t.Fatalf("%+v", st.Differences)
		}
	})
	t.Run("content without a repository", func(t *testing.T) {
		dir := gitlinkRepo(t)
		subFile(t, dir)
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantKinds(t, st, err, map[string]gitproto.DiffKind{"sm": gitproto.DiffGitlink})
		if !strings.Contains(st.Differences[0].Detail, "not a repository") {
			t.Fatalf("%+v", st.Differences)
		}
	})
	t.Run("a directory whose .git cannot be looked up", func(t *testing.T) {
		dir := gitlinkRepo(t)
		subFile(t, dir)
		noPerm(t, filepath.Join(dir, "sm"), 0o400)
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "permission denied")
		if strings.Contains(err.Error(), "submodule") {
			t.Fatalf("a lookup failure reported as a submodule failure: %v", err)
		}
	})
	t.Run("a .git that is not a repository", func(t *testing.T) {
		dir := gitlinkRepo(t)
		if err := os.MkdirAll(filepath.Join(dir, "sm", ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, `worktree: submodule "sm":`)
	})
	t.Run("a repository that cannot be read", func(t *testing.T) {
		dir := gitlinkRepo(t)
		if err := os.Mkdir(filepath.Join(dir, "sm"), 0o755); err != nil {
			t.Fatal(err)
		}
		git(t, filepath.Join(dir, "sm"), "init", "-q", "-b", "main") // no commit: HEAD is unborn
		var err error
		func() {
			// A deleted guard leaves a nil status behind: say so, by an
			// assertion, rather than by a crash.
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("the failure of the submodule was not returned: panic %v", p)
				}
			}()
			_, err = wtCheck(t, dir, gitproto.WorktreeOptions{})
		}()
		wantErr(t, err, `submodule "sm":`)
		if !errors.Is(err, gitproto.ErrUnbornHead) {
			t.Fatalf("the cause is lost: %v", err)
		}
	})
}

// failAt cancels exactly one Err call, the n-th: a cancellation that only the
// check made at that point can see.
type failAt struct {
	context.Context
	n int
}

func (c *failAt) Err() error {
	switch {
	case c.n == 0:
		c.n = -1
		return context.Canceled
	case c.n > 0:
		c.n--
	}
	return nil
}

// TestWorktreeEveryContextCheckIsLive walks a one-shot cancellation across every
// Err call of a whole check (tree walk, index, compare, file reads, untracked
// walk): each must end the check with the cancellation, so none can be dropped.
func TestWorktreeEveryContextCheckIsLive(t *testing.T) {
	dir := wtRepo(t)
	write(t, filepath.Join(dir, "untracked.txt"), "u")
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for n := 0; n < 2000; n++ {
		ctx := &failAt{context.Background(), n}
		_, err := gitproto.CheckWorktree(ctx, r, gitproto.WorktreeOptions{})
		if ctx.n != -1 { // the cancellation never came: the run made fewer calls
			if err != nil {
				t.Fatalf("n=%d: no cancellation, yet %v", n, err)
			}
			if n < 20 {
				t.Fatalf("only %d context checks in a whole run", n)
			}
			return
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancellation at check %d is lost: %v", n, err)
		}
	}
	t.Fatal("never reached the end of a run")
}
