package gitproto_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// putObj writes a loose object (fixture builder, no git involved) and returns
// its hex id.
func putObj(t testing.TB, dir, typ string, data []byte) string {
	t.Helper()
	raw := append([]byte(fmt.Sprintf("%s %d\x00", typ, len(data))), data...)
	sum := sha1.Sum(raw)
	h := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, ".git", "objects", h[:2], h[2:])
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	_, _ = w.Write(raw)
	_ = w.Close()
	if err := os.WriteFile(p, z.Bytes(), 0o444); err != nil {
		t.Fatal(err)
	}
	return h
}

type treeEnt struct{ mode, name, id string }

func treeBytes(t testing.TB, es []treeEnt) []byte {
	t.Helper()
	var b bytes.Buffer
	for _, e := range es {
		raw, err := hex.DecodeString(e.id)
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(e.mode + " " + e.name + "\x00")
		b.Write(raw)
	}
	return b.Bytes()
}

// newEmptyRepo is an initialised repository with no commit.
func newEmptyRepo(t testing.TB) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	return dir
}

// commitRoot makes HEAD point at a commit of the given tree.
func commitRoot(t testing.TB, dir, tree string) {
	t.Helper()
	c := putObj(t, dir, "commit", []byte("tree "+tree+"\nauthor t <t@e> 1 +0000\ncommitter t <t@e> 1 +0000\n\nx\n"))
	if err := os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), []byte(c+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeRefusesCaseFoldCollision(t *testing.T) {
	dir := newEmptyRepo(t)
	f := putObj(t, dir, "blob", []byte("1"))
	l := putObj(t, dir, "blob", []byte(t.TempDir()))
	sub := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "f", f}}))
	// "SUB" (symlink) sorts before "sub" (tree); on a case-insensitive disk they are one path.
	root := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"120000", "SUB", l}, {"40000", "sub", sub}}))
	commitRoot(t, dir, root)
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("case-fold collision accepted")
	}
}

func TestWorktreeRefusesSameNameTwice(t *testing.T) {
	dir := newEmptyRepo(t)
	f := putObj(t, dir, "blob", []byte("1"))
	l := putObj(t, dir, "blob", []byte("elsewhere"))
	sub := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "f", f}}))
	root := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"120000", "sub", l}, {"40000", "sub", sub}}))
	commitRoot(t, dir, root)
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("one name as symlink and directory accepted")
	}
}

func TestWorktreeCommittedTreeWithoutIndexIsDirty(t *testing.T) {
	dir := newEmptyRepo(t)
	f := putObj(t, dir, "blob", []byte("1"))
	sub := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "b", f}}))
	root := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "a", f}, {"40000", "a.d", sub}}))
	commitRoot(t, dir, root)
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil {
		t.Fatalf("legal tree refused: %v", err)
	}
	if st.Clean() {
		t.Fatal("an empty index against a committed tree is dirty")
	}
}

func TestWorktreeRefusesUnknownMode(t *testing.T) {
	dir := newEmptyRepo(t)
	f := putObj(t, dir, "blob", []byte("1"))
	root := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100666", "a", f}}))
	commitRoot(t, dir, root)
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestWorktreeGitlinkDepth(t *testing.T) {
	for _, n := range []int{3, 6} {
		dir := t.TempDir()
		git(t, dir, "init", "-q", "-b", "main")
		write(t, filepath.Join(dir, "r"), "r")
		dirs := []string{dir}
		for i := 0; i < n; i++ {
			s := filepath.Join(dirs[len(dirs)-1], "m")
			if err := os.MkdirAll(s, 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, s, "init", "-q", "-b", "main")
			write(t, filepath.Join(s, "a"), "a")
			git(t, s, "add", "a")
			dirs = append(dirs, s)
		}
		for i := len(dirs) - 1; i >= 0; i-- {
			if i < len(dirs)-1 {
				h := git(t, dirs[i+1], "rev-parse", "HEAD")
				git(t, dirs[i], "update-index", "--add", "--cacheinfo", "160000,"+h+",m")
			}
			git(t, dirs[i], "add", "-A", "--ignore-errors")
			git(t, dirs[i], "commit", "-q", "-m", "c")
		}
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		clean := err == nil && st.Clean()
		if clean != (n < 4) {
			t.Errorf("%d nested gitlinks: clean=%v err=%v", n, clean, err)
		}
		if n > 3 && (err == nil || !strings.Contains(err.Error(), "nested deeper than")) {
			t.Errorf("%d nested gitlinks: error %v does not name the depth bound", n, err)
		}
	}
}

func TestWorktreeFifoDoesNotHang(t *testing.T) {
	for _, name := range []string{"index", "HEAD"} {
		t.Run(name, func(t *testing.T) {
			dir := wtRepo(t)
			p := filepath.Join(dir, ".git", name)
			_ = os.Remove(p)
			if err := mkfifo(p); err != nil {
				t.Skip("mkfifo:", err)
			}
			done := make(chan error, 1)
			go func() {
				r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
				if err != nil {
					done <- err // refusing to open is a refusal, not a hang
					return
				}
				defer r.Close()
				_, err = gitproto.CheckWorktree(context.Background(), r, gitproto.WorktreeOptions{})
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil && name == "HEAD" {
					t.Fatal("a FIFO HEAD answered")
				}
			case <-time.After(10 * time.Second):
				// release a blocked open so the goroutine ends
				if f, err := os.OpenFile(p, os.O_RDWR, 0); err == nil {
					f.Close()
				}
				t.Fatal("blocked on a FIFO")
			}
		})
	}
}

func TestWorktreePackedRefsNoAmplification(t *testing.T) {
	dir := wtRepo(t)
	const size = 4 << 20
	write(t, filepath.Join(dir, ".git", "packed-refs"), strings.Repeat("\n", size))
	write(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/nothing\n")
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Skip("repo refused the file already:", err)
	}
	defer r.Close()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	_, err = gitproto.CheckWorktree(context.Background(), r, gitproto.WorktreeOptions{})
	runtime.ReadMemStats(&m1)
	if err == nil {
		t.Fatal("a HEAD with no commit answered")
	}
	// The old reader allocated about 26 times the file; the race detector
	// alone inflates the figure to about 5 times, so the bound sits between.
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 10*size {
		t.Fatalf("%d MiB allocated for a %d MiB packed-refs", alloc>>20, size>>20)
	}
}

// TestWorktreeBombs runs the bomb inputs in a child process under GOMEMLIMIT
// and asserts a REFUSAL (an error), not a crash or a hang.
func TestWorktreeBombs(t *testing.T) {
	for _, mode := range []string{"treebomb", "indexbomb"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorktreeBombChild$", "-test.v")
			c.Env = append(os.Environ(), "GITPROTO_BOMB="+mode, "GOMEMLIMIT=96MiB")
			out, err := c.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("hung\n%s", out)
			}
			if !strings.Contains(string(out), "REFUSED "+mode) {
				t.Fatalf("not a refusal (err=%v)\n%s", err, out)
			}
		})
	}
}

func TestWorktreeBombChild(t *testing.T) {
	mode := os.Getenv("GITPROTO_BOMB")
	if mode == "" {
		t.Skip("child only")
	}
	dir := newEmptyRepo(t)
	switch mode {
	case "treebomb":
		// 26 levels of two entries naming the same subtree: 2^26 paths
		b := putObj(t, dir, "blob", []byte("1"))
		id := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "f", b}}))
		for i := 0; i < 26; i++ {
			id = putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"40000", "a", id}, {"40000", "b", id}}))
		}
		commitRoot(t, dir, id)
	case "indexbomb":
		// an index that declares far more entries than its size can hold
		var b bytes.Buffer
		b.WriteString("DIRC\x00\x00\x00\x02\x7f\xff\xff\xff")
		sum := sha1.Sum(b.Bytes())
		b.Write(sum[:])
		write(t, filepath.Join(dir, ".git", "index"), b.String())
		root := putObj(t, dir, "tree", nil)
		commitRoot(t, dir, root)
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil {
		fmt.Println("REFUSED", mode)
		return
	}
	fmt.Printf("ANSWERED %s %+v\n", mode, st)
}
