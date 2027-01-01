package gitproto_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/index"
)

// allocated is what f allocated, in bytes, over its whole run.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// An index larger than what is left of MaxTotalBytes is refused from its size,
// before a byte of it is read.
func TestWorktreeIndexIsRefusedBeforeItIsRead(t *testing.T) {
	dir := wtRepo(t)
	const size = 16 << 20
	if err := os.Truncate(filepath.Join(dir, ".git", "index"), size); err != nil {
		t.Fatal(err)
	}
	var err error
	got := allocated(func() {
		_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 64 << 10})
	})
	wantErr(t, err, "reading the index would pass the total of 65536 bytes")
	if got > 2<<20 {
		t.Errorf("a refused %d byte index allocated %d bytes", size, got)
	}
}

// A commit larger than what is left is refused from its size, before it is read.
func TestWorktreeCommitIsRefusedBeforeItIsRead(t *testing.T) {
	const msg = 4 << 20
	dir := wtRepo(t)
	body := filepath.Join(t.TempDir(), "msg")
	if err := os.WriteFile(body, []byte(strings.Repeat("m", msg)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "commit", "-q", "--allow-empty", "-F", body)
	var err error
	got := allocated(func() {
		_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 256 << 10})
	})
	wantErr(t, err, "reading a commit would pass")
	if got > msg/2 {
		t.Errorf("a refused %d byte commit allocated %d bytes", msg, got)
	}
}

// A large tree is cut at what is left of the budget, so the refusal costs far
// less than the successful check that reads it, packed or not.
func TestWorktreeTreeIsRefusedBeforeItIsRead(t *testing.T) {
	for _, packed := range []bool{false, true} {
		t.Run(fmt.Sprintf("packed=%v", packed), func(t *testing.T) {
			dir := wtRepo(t)
			for i := 0; i < 8000; i++ {
				write(t, filepath.Join(dir, fmt.Sprintf("%040d", i)), "x")
			}
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-qm", "many")
			if packed {
				git(t, dir, "gc", "-q")
			}
			floor := minBudget(t, dir)
			var full uint64
			full = allocated(func() {
				if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: floor}); err != nil {
					t.Fatal(err)
				}
			})
			var refused uint64
			var msg string
			for b := floor - 128<<10; b > 0 && msg == ""; b -= 128 << 10 {
				var err error
				a := allocated(func() {
					_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
				})
				if err != nil && strings.Contains(err.Error(), "reading a tree would pass") {
					msg, refused = err.Error(), a
				}
			}
			if msg == "" {
				t.Fatalf("no budget under the floor %d was refused at a tree read", floor)
			}
			// the tree is about 500 KB: the refusal must not have paid for it
			if refused+400<<10 > full {
				t.Errorf("the refusal allocated %d bytes against %d for the whole check", refused, full)
			}
		})
	}
}

// The budget is charged the in-memory size of the decoded index, not only its
// file: a version 4 index, which stores paths compressed, costs as much as a
// version 2 one holding the same paths.
func TestWorktreeChargesTheExpandedIndex(t *testing.T) {
	dir := wtRepo(t)
	var paths int64
	n := int64(0)
	for i := 0; i < 400; i++ {
		name := fmt.Sprintf("%s%04d", strings.Repeat("d", 60), i)
		write(t, filepath.Join(dir, name), "x")
		paths += int64(len(name))
		n++
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "long")
	git(t, dir, "update-index", "--index-version", "4")
	fi, err := os.Stat(filepath.Join(dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	floor := minBudget(t, dir)
	want := fi.Size() + n*index.EntryOverhead + paths
	if floor < want {
		t.Errorf("floor %d is under the index file %d plus %d entries of overhead plus %d path bytes = %d",
			floor, fi.Size(), n, paths, want)
	}
}

func padConfig(t *testing.T, path string, n int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, []byte("# "+strings.Repeat("p", n-3)+"\n")...)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The config read for the ref storage is charged by the byte, the top
// repository's and each submodule's.
func TestWorktreeChargesTheConfigByTheByte(t *testing.T) {
	const pad = 10000
	t.Run("top", func(t *testing.T) {
		a, b := wtRepo(t), wtRepo(t)
		padConfig(t, filepath.Join(b, ".git", "config"), pad)
		if d := minBudget(t, b) - minBudget(t, a); d != pad {
			t.Errorf("%d bytes of config moved the floor by %d", pad, d)
		}
	})
	t.Run("submodule", func(t *testing.T) {
		a, b := sharedModuleRepo(t, 1, 16), sharedModuleRepo(t, 1, 16)
		padConfig(t, filepath.Join(b, ".git", "modules", "x", "config"), pad)
		if d := minBudget(t, b) - minBudget(t, a); d != pad {
			t.Errorf("%d bytes of submodule config moved the floor by %d", pad, d)
		}
	})
}

// A gitfile that does not start with "gitdir: " is refused.
func TestWorktreeRefusesAGitfileWithoutItsPrefix(t *testing.T) {
	dir := sharedModuleRepo(t, 1, 16)
	write(t, filepath.Join(dir, "g0", ".git"), "../.git/modules/x\n")
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	wantErr(t, err, "malformed file")
}
