package gitproto_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// wantErr fails unless err is non-nil and says want: an error that is merely
// non-nil is how a deleted guard hides behind a later one.
func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one saying %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not say %q", err, want)
	}
}

// setBranch points refs/heads/main at the given content.
func setBranch(t *testing.T, dir, content string) {
	t.Helper()
	write(t, filepath.Join(dir, ".git", "refs", "heads", "main"), content)
}

// rawEnt is one entry of a hand-made version 2 index.
type rawEnt struct {
	mode uint32
	id   string
	path string
}

func rawIndex(t *testing.T, es []rawEnt) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("DIRC")
	b.Write(binary.BigEndian.AppendUint32(nil, 2))
	b.Write(binary.BigEndian.AppendUint32(nil, uint32(len(es))))
	for _, e := range es {
		start := b.Len()
		b.Write(make([]byte, 24))
		b.Write(binary.BigEndian.AppendUint32(nil, e.mode))
		b.Write(make([]byte, 12))
		raw, err := hex.DecodeString(e.id)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.Write(binary.BigEndian.AppendUint16(nil, uint16(len(e.path))))
		b.WriteString(e.path)
		b.WriteByte(0)
		for (b.Len()-start)%8 != 0 {
			b.WriteByte(0)
		}
	}
	sum := sha1.Sum(b.Bytes())
	b.Write(sum[:])
	return b.Bytes()
}

const missingID = "1111111111111111111111111111111111111111"

// nested wraps a one-blob tree in n directories named "d".
func nested(t *testing.T, dir string, n int) string {
	t.Helper()
	f := putObj(t, dir, "blob", []byte("1"))
	id := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "f", f}}))
	for i := 0; i < n; i++ {
		id = putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"40000", "d", id}}))
	}
	return id
}

func TestWorktreeRefusalsSayWhy(t *testing.T) {
	longName := strings.Repeat("a", 255)
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		opt   gitproto.WorktreeOptions
		want  string
	}{
		{"reftable", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, ".git", "reftable"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, gitproto.WorktreeOptions{}, "ref storage is not the files backend"},
		{"branch is garbage", func(t *testing.T, dir string) {
			setBranch(t, dir, "not a ref\n")
		}, gitproto.WorktreeOptions{}, "is not a ref this reader understands"},
		{"packed-refs is a directory", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, ".git", "packed-refs"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, gitproto.WorktreeOptions{}, "reading packed-refs"},
		{"symbolic ref loop", func(t *testing.T, dir string) {
			setBranch(t, dir, "ref: refs/heads/main\n")
		}, gitproto.WorktreeOptions{}, "symbolic ref chain too deep"},
		{"commit object missing", func(t *testing.T, dir string) {
			setBranch(t, dir, missingID+"\n")
		}, gitproto.WorktreeOptions{}, "worktree: commit " + missingID + ":"},
		{"HEAD is a blob", func(t *testing.T, dir string) {
			setBranch(t, dir, putObj(t, dir, "blob", []byte("x"))+"\n")
		}, gitproto.WorktreeOptions{}, "is a blob, not a commit"},
		{"commit without a tree", func(t *testing.T, dir string) {
			setBranch(t, dir, putObj(t, dir, "commit", []byte("author a <a@b> 1 +0000\n\nx\n"))+"\n")
		}, gitproto.WorktreeOptions{}, "commit "},
		{"root tree missing", func(t *testing.T, dir string) {
			commitRoot(t, dir, missingID)
		}, gitproto.WorktreeOptions{}, "worktree: tree " + missingID + ":"},
		{"root tree is a blob", func(t *testing.T, dir string) {
			commitRoot(t, dir, putObj(t, dir, "blob", []byte("x")))
		}, gitproto.WorktreeOptions{}, "is a blob, not a tree"},
		{"tree work budget", func(t *testing.T, dir string) {
			commitRoot(t, dir, nested(t, dir, 2))
		}, gitproto.WorktreeOptions{MaxTreeWork: 5000}, "trees worth more than 5000 bytes of work"},
		{"too deep", func(t *testing.T, dir string) {
			commitRoot(t, dir, nested(t, dir, 257))
		}, gitproto.WorktreeOptions{}, "tree deeper than 256 levels"},
		{"too many paths", func(t *testing.T, dir string) {
			f := putObj(t, dir, "blob", []byte("1"))
			commitRoot(t, dir, putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "a", f}, {"100644", "b", f}})))
		}, gitproto.WorktreeOptions{MaxTracked: 1}, "more than 1 paths in the HEAD tree"},
		{"path too long", func(t *testing.T, dir string) {
			f := putObj(t, dir, "blob", []byte("1"))
			id := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", longName, f}}))
			for i := 0; i < 16; i++ {
				id = putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"40000", longName, id}}))
			}
			commitRoot(t, dir, id)
		}, gitproto.WorktreeOptions{}, "path of more than 4096 bytes in the tree"},
		{"mode in the tree", func(t *testing.T, dir string) {
			f := putObj(t, dir, "blob", []byte("1"))
			commitRoot(t, dir, putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100666", "a", f}})))
		}, gitproto.WorktreeOptions{}, `bad mode "100666"`},
		{"case-folded twins in the tree", func(t *testing.T, dir string) {
			f := putObj(t, dir, "blob", []byte("1"))
			commitRoot(t, dir, putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "A", f}, {"100644", "a", f}})))
		}, gitproto.WorktreeOptions{}, `paths "A" and "a" are one name`},
		{"file and directory in the tree", func(t *testing.T, dir string) {
			f := putObj(t, dir, "blob", []byte("1"))
			sub := putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"100644", "f", f}}))
			commitRoot(t, dir, putObj(t, dir, "tree", treeBytes(t, []treeEnt{{"120000", "SUB", f}, {"40000", "sub", sub}})))
		}, gitproto.WorktreeOptions{}, "is a file or link, and a directory of"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := newEmptyRepo(t)
			c.setup(t, dir)
			_, err := wtCheck(t, dir, c.opt)
			wantErr(t, err, c.want)
		})
	}
}

func TestWorktreeTreeDepthBoundary(t *testing.T) {
	dir := newEmptyRepo(t)
	commitRoot(t, dir, nested(t, dir, 256))
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil {
		t.Fatalf("a tree of exactly the allowed depth: %v", err)
	}
	if st.Clean() {
		t.Fatal("an empty index against a committed tree is dirty")
	}
}

func TestWorktreeIndexRefusalsSayWhy(t *testing.T) {
	blob := func(t *testing.T, dir string) string { return putObj(t, dir, "blob", []byte("1")) }
	cases := []struct {
		name  string
		index func(t *testing.T, dir string) []byte
		opt   gitproto.WorktreeOptions
		want  string
	}{
		{"too large", func(t *testing.T, dir string) []byte {
			return rawIndex(t, []rawEnt{{0o100644, blob(t, dir), "a"}})
		}, gitproto.WorktreeOptions{MaxIndexBytes: 16}, "index larger than 16 bytes"},
		{"not an index", func(t *testing.T, dir string) []byte {
			return []byte("this is not an index file at all, not even close to one")
		}, gitproto.WorktreeOptions{}, "gitproto: worktree: "},
		{"dot-git path", func(t *testing.T, dir string) []byte {
			return rawIndex(t, []rawEnt{{0o100644, blob(t, dir), ".git/x"}})
		}, gitproto.WorktreeOptions{}, "has a component git never stores"},
		{"twins", func(t *testing.T, dir string) []byte {
			b := blob(t, dir)
			return rawIndex(t, []rawEnt{{0o100644, b, "A"}, {0o100644, b, "a"}})
		}, gitproto.WorktreeOptions{}, `paths "A" and "a" are one name`},
		{"mode", func(t *testing.T, dir string) []byte {
			return rawIndex(t, []rawEnt{{0o100666, blob(t, dir), "a"}})
		}, gitproto.WorktreeOptions{}, `index entry "a" has mode 100666`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := newEmptyRepo(t)
			commitRoot(t, dir, putObj(t, dir, "tree", nil))
			if err := os.WriteFile(filepath.Join(dir, ".git", "index"), c.index(t, dir), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := wtCheck(t, dir, c.opt)
			wantErr(t, err, c.want)
			if c.name == "not an index" && strings.Contains(err.Error(), "reading the index") {
				t.Fatalf("a parse failure reported as a read failure: %v", err)
			}
		})
	}
}

func TestWorktreeIndexIsADirectory(t *testing.T) {
	dir := newEmptyRepo(t)
	commitRoot(t, dir, putObj(t, dir, "tree", nil))
	if err := os.Mkdir(filepath.Join(dir, ".git", "index"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	wantErr(t, err, "reading the index")
}

func TestWorktreeNoWorkTree(t *testing.T) {
	dir := newEmptyRepo(t)
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, err = gitproto.CheckWorktree(context.Background(), r, gitproto.WorktreeOptions{})
	wantErr(t, err, "the repository has no work tree")
}

func TestWorktreeMissingWorkTreeDirectory(t *testing.T) {
	dir := newEmptyRepo(t)
	commitRoot(t, dir, putObj(t, dir, "tree", nil))
	gone := filepath.Join(t.TempDir(), "gone")
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: gone, SkipOwnership: true})
	if err != nil {
		t.Skip("repo refuses a missing work tree already:", err)
	}
	defer r.Close()
	_, err = gitproto.CheckWorktree(context.Background(), r, gitproto.WorktreeOptions{})
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing work tree directory: %v", err)
	}
}

// countCtx reports no error for its first n Err calls, then context.Canceled:
// a cancellation that arrives at a chosen point of the walk.
type countCtx struct {
	context.Context
	n int
}

func (c *countCtx) Err() error {
	if c.n > 0 {
		c.n--
		return nil
	}
	return context.Canceled
}

func TestWorktreeCancelledMidRead(t *testing.T) {
	dir := newEmptyRepo(t)
	write(t, filepath.Join(dir, "a.txt"), strings.Repeat("x", 1<<16))
	git(t, dir, "add", "a.txt")
	git(t, dir, "commit", "-qm", "c")
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Probe how many Err calls precede the compare loop, then cancel inside the read.
	for n := 0; n < 64; n++ {
		_, err = gitproto.CheckWorktree(&countCtx{context.Background(), n}, r, gitproto.WorktreeOptions{})
		if err != nil && strings.Contains(err.Error(), `"a.txt"`) {
			return
		}
	}
	t.Fatalf("a cancellation inside the file read never reported: %v", err)
}
