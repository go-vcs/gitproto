package gitproto_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
)

// objectBytes is what a check reads from the object store of the repository at
// dir: the HEAD commit and every distinct tree under it.
func objectBytes(t *testing.T, dir string) int64 {
	t.Helper()
	size := func(rev string) int64 {
		var n int64
		if _, err := fmt.Sscan(git(t, dir, "cat-file", "-s", rev), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	total := size("HEAD")
	seen := map[string]bool{}
	ids := []string{strings.TrimSpace(git(t, dir, "rev-parse", "HEAD^{tree}"))}
	for _, line := range strings.Split(git(t, dir, "ls-tree", "-r", "-t", "HEAD"), "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == "tree" {
			ids = append(ids, f[2])
		}
	}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			total += size(id)
		}
	}
	return total
}

// sharedModuleRepo is a repository with n gitlinks whose gitfiles all name the
// same git directory, .git/modules/x, whose HEAD is the recorded commit and
// carries a message of msg bytes. It stands for any set of submodules whose
// commits are large.
func sharedModuleRepo(t *testing.T, n, msg int) string {
	t.Helper()
	dir := wtRepo(t)
	src := t.TempDir()
	git(t, src, "init", "-q", "-b", "main")
	body := filepath.Join(t.TempDir(), "msg")
	if err := os.WriteFile(body, []byte(strings.Repeat("m", msg)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, src, "commit", "-q", "--allow-empty", "-F", body)
	head := git(t, src, "rev-parse", "HEAD")
	mod := filepath.Join(dir, ".git", "modules", "x")
	git(t, dir, "clone", "-q", "--bare", src, mod)
	git(t, mod, "config", "core.bare", "false")
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("g%d", i)
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, name, ".git"), "gitdir: ../.git/modules/x\n")
		git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+head+","+name)
	}
	git(t, dir, "commit", "-qm", "gitlinks")
	return dir
}

// Every commit and tree read from an object store is charged to MaxTotalBytes:
// a submodule whose HEAD commit is large cannot be read again and again for free.
func TestWorktreeObjectReadsAreCharged(t *testing.T) {
	const n, msg = 8, 1 << 20
	dir := sharedModuleRepo(t, n, msg)
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("the repository is not clean to begin with: %v %+v", err, st)
	}
	// the n commits alone are n MiB: this budget leaves room for the files and
	// indexes but not for them
	_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: (n - 2) * msg})
	wantErr(t, err, "MaxTotalBytes")
	wantErr(t, err, "a commit")
}

// A tree read is charged as well, the top one included.
func TestWorktreeTreeReadsAreCharged(t *testing.T) {
	dir := wtRepo(t)
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 100})
	if err == nil {
		t.Fatal("a 100 byte budget read a whole repository")
	}
	wantErr(t, err, "MaxTotalBytes")
	// The budget pays for the config, the refs and the pack indexes before the
	// first object, and every object read is cut at what is left: raising the
	// budget from the bytes of the objects alone reaches a budget that holds the
	// commit and refuses a tree.
	floor := minBudget(t, dir)
	var found string
	for b := objectBytes(t, dir); b < floor; b++ {
		_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		if err != nil && strings.Contains(err.Error(), "reading a tree would pass") {
			found = err.Error()
			break
		}
	}
	if found == "" {
		t.Fatalf("no budget below the floor %d was refused at a tree read", floor)
	}
}

func TestWorktreeSubmoduleCountIsBounded(t *testing.T) {
	dir := sharedModuleRepo(t, 3, 16)
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxSubmodules: 3})
	if err != nil || !st.Clean() {
		t.Fatalf("three submodules at a limit of three: %v %+v", err, st)
	}
	_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxSubmodules: 2})
	wantErr(t, err, "MaxSubmodules")
}

// git's own layout of a submodule inside a submodule keeps its git directory
// under the top .git/modules: it opens and checks clean.
func TestWorktreeNestedSubmodulesInGitsLayout(t *testing.T) {
	c := wtRepo(t)
	b := wtRepo(t)
	git(t, b, "-c", "protocol.file.allow=always", "submodule", "add", "-q", c, "inner")
	git(t, b, "commit", "-qam", "add inner")
	a := wtRepo(t)
	git(t, a, "-c", "protocol.file.allow=always", "submodule", "add", "-q", b, "outer")
	git(t, a, "commit", "-qam", "add outer")
	parent := t.TempDir()
	git(t, parent, "-c", "protocol.file.allow=always", "clone", "-q", "--recurse-submodules", a, "top")
	top := filepath.Join(parent, "top")
	if _, err := os.Stat(filepath.Join(top, ".git", "modules", "outer", "modules", "inner")); err != nil {
		t.Fatalf("not git's nested layout: %v", err)
	}
	st, err := wtCheck(t, top, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("nested submodules: %v %+v", err, st)
	}
	// and a change at the innermost level is found there
	write(t, filepath.Join(top, "outer", "inner", "a.txt"), "changed")
	st, err = wtCheck(t, top, gitproto.WorktreeOptions{})
	if err != nil || st.Clean() {
		t.Fatalf("a modified file in the innermost submodule: %v %+v", err, st)
	}
	if got := st.Differences[0].Path; got != "outer/inner/a.txt" {
		t.Fatalf("difference at %q", got)
	}
}
