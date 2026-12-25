package gitproto_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// answersIn fails the test when f has not returned after d: a refusal that
// blocks is no refusal.
func answersIn(t *testing.T, d time.Duration, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("no answer after %v", d)
		return nil
	}
}

// deepV4 is a version 4 index of n entries whose paths share a long prefix, so
// that every entry costs a few bytes in the file and a whole path in memory.
func deepV4(n int) []byte {
	b := []byte("DIRC")
	b = binary.BigEndian.AppendUint32(b, 4)
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	prefix := strings.Repeat("a/", 2046)
	prev := ""
	for i := 0; i < n; i++ {
		p := prefix + fmt.Sprintf("%04x", i)
		head := make([]byte, 62)
		binary.BigEndian.PutUint32(head[24:28], 0o100644)
		b = append(b, head...)
		common := 0
		for common < len(prev) && common < len(p) && prev[common] == p[common] {
			common++
		}
		b = append(b, byte(len(prev)-common))
		b = append(b, p[common:]...)
		b = append(b, 0)
		prev = p
	}
	return append(b, make([]byte, 20)...)
}

// The index is charged for what it holds once decoded, not for its size on disk.
func TestWorktreeChargesTheDecodedIndex(t *testing.T) {
	dir := wtRepo(t)
	idx := deepV4(1 << 12)
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), idx, 0o644); err != nil {
		t.Fatal(err)
	}
	// the file itself is a fraction of the budget; what it decodes to is not
	budget := int64(1 << 20)
	if int64(len(idx)) > budget/2 {
		t.Fatalf("the fixture is too large for the test: %d bytes", len(idx))
	}
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: budget})
	wantErr(t, err, "MaxBytes")
}

// An index path is bounded in components, at the same depth as a tree.
func TestWorktreeIndexPathComponentBound(t *testing.T) {
	for _, tc := range []struct {
		dirs int
		want string
	}{{256, ""}, {257, "components"}} {
		dir := emptyHead(t)
		path := strings.Repeat("d/", tc.dirs) + "f"
		setIndex(t, dir, []rawEnt{{0o100644, missingID, path}})
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if tc.want == "" {
			if err != nil && strings.Contains(err.Error(), "components") {
				t.Fatalf("%d components refused: %v", tc.dirs+1, err)
			}
			continue
		}
		wantErr(t, err, tc.want)
	}
}

// dag is a tree of depth levels in which every level names the one below it
// twice: 2^depth paths from a handful of objects.
func dag(t *testing.T, dir string, depth int) string {
	t.Helper()
	leaf := putObj(t, dir, "blob", []byte("1"))
	id := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "f", leaf}}))
	a, b := strings.Repeat("a", 255), strings.Repeat("b", 255)
	for i := 0; i < depth; i++ {
		id = putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"40000", a, id}, {"40000", b, id}}))
	}
	return id
}

// A tree reached from several parents is enumerated once per parent, and every
// path it yields is charged.
func TestWorktreeChargesEveryTreePath(t *testing.T) {
	dir := newEmptyRepo(t)
	commitRoot(t, dir, dag(t, dir, 14))
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 1 << 20})
	wantErr(t, err, "MaxTotalBytes")
	wantErr(t, err, "a tree path")
}

// A context that has ended stops the enumeration of a large tree at once.
func TestWorktreeEnumerationStopsWithItsContext(t *testing.T) {
	dir := newEmptyRepo(t)
	commitRoot(t, dir, dag(t, dir, 14))
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = answersIn(t, 10*time.Second, func() error {
		_, err := gitproto.CheckWorktree(ctx, r, gitproto.WorktreeOptions{})
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled context: %v", err)
	}
}

// A submodule's packed-refs is read under what is left of MaxTotalBytes.
func TestWorktreeChargesSubmodulePackedRefs(t *testing.T) {
	dir := sharedModuleRepo(t, 1, 16)
	p := filepath.Join(dir, ".git", "modules", "x", "packed-refs")
	old, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("#\n", 4<<20) // 8 MiB of comments
	write(t, p, string(old)+pad)
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("a packed-refs file within every bound: %v %+v", err, st)
	}
	_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 4 << 20})
	wantErr(t, err, "MaxTotalBytes")
	wantErr(t, err, "packed-refs")
}

// A ref file is charged to the budget too.
func TestWorktreeChargesRefFiles(t *testing.T) {
	dir := wtRepo(t)
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 40})
	wantErr(t, err, "MaxTotalBytes")
}

// A `.git` that is not a regular file is refused, and the check does not wait
// on it.
func TestWorktreeSubmoduleGitFileIsNotAFIFO(t *testing.T) {
	dir := sharedModuleRepo(t, 1, 16)
	p := filepath.Join(dir, "g0", ".git")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := mkfifo(p); err != nil {
		t.Skip(err)
	}
	err := answersIn(t, 5*time.Second, func() error {
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		return err
	})
	if err == nil {
		t.Fatal("a FIFO named .git was accepted")
	}
}

// minBudget is the smallest MaxTotalBytes under which the check of dir answers
// at all. A budget that passes passes every larger one.
func minBudget(t *testing.T, dir string) int64 {
	t.Helper()
	lo, hi := int64(0), int64(1<<30)
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: hi}); err != nil {
		t.Fatalf("the check fails under a budget of %d: %v", hi, err)
	}
	for lo < hi {
		mid := (lo + hi) / 2
		if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: mid}); err == nil {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// fakeDirInfo makes the handle of a directory look like a regular file's, the
// way a directory swapped for something else between the listing and the open
// would show.
func fakeDirInfo(t *testing.T, match string) {
	t.Helper()
	reg := filepath.Join(t.TempDir(), "reg")
	write(t, reg, "x")
	other, err := os.Stat(reg)
	if err != nil {
		t.Fatal(err)
	}
	gitproto.SeamStatFile(t, func(f *os.File) (fs.FileInfo, error) {
		fi, err := f.Stat()
		if err == nil && fi.IsDir() && strings.HasSuffix(f.Name(), match) {
			return other, nil
		}
		return fi, err
	})
}

func TestWorktreeGitlinkDirectoryIsJudgedOnItsHandle(t *testing.T) {
	dir := sharedModuleRepo(t, 1, 16)
	fakeDirInfo(t, "g0")
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	wantErr(t, err, "not a directory any more")
}

func TestWorktreeWalkedDirectoryIsJudgedOnItsHandle(t *testing.T) {
	dir := wtRepo(t)
	if err := os.Mkdir(filepath.Join(dir, "fresh"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "fresh", "n.txt"), "n")
	fakeDirInfo(t, "fresh")
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	wantErr(t, err, "not a directory any more")
}

// In a linked worktree a submodule's git directory is confined to the linked
// worktree's own git directory, not to the common one: a gitfile naming the
// main checkout's module directory is refused.
func TestWorktreeLinkedWorktreeConfinesItsSubmodules(t *testing.T) {
	c := subRepo(t)
	main := wtRepo(t)
	git(t, main, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "mod")
	git(t, main, "commit", "-qam", "add mod")
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, main, "worktree", "add", "-q", "--detach", linked)
	git(t, linked, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "-q")
	st, err := wtCheck(t, linked, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("the linked worktree is not clean to begin with: %v %+v", err, st)
	}
	theirs := filepath.Join(main, ".git", "modules", "mod")
	if _, err := os.Stat(theirs); err != nil {
		t.Fatalf("the main checkout has no module directory: %v", err)
	}
	write(t, filepath.Join(linked, "mod", ".git"), "gitdir: "+theirs+"\n")
	_, err = wtCheck(t, linked, gitproto.WorktreeOptions{})
	if !errors.Is(err, repo.ErrConfined) {
		t.Fatalf("a module directory of another checkout: %v", err)
	}
}
