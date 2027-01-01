package gitproto_test

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/objects"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/repo"
)

// These tests compare two fixtures that differ by a known number of bytes at
// ONE site and assert that the smallest budget under which the check answers
// rises by exactly that many bytes (times the number of places the check holds
// that site). A bound only asserted at "the budget is refused somewhere" lets a
// check that stops charging a site pass, because the smaller floor is judged
// against itself.

// shaped is wtRepo's kind of repository with a directory of three one-byte
// files whose names have the given lengths.
func shaped(t *testing.T, dirLen, fileLen int) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	d := filepath.Join(dir, strings.Repeat("d", dirLen))
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		write(t, filepath.Join(d, string(rune('a'+i))+strings.Repeat("f", fileLen-1)), "x")
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "c1")
	return dir
}

// A name longer by 8 bytes costs, per path, the bytes of the tree entry, the
// tree path, the decoded tree entry, the index entry, the path held for the
// comparison and the two clash lists: seven holdings of each file name. A
// directory name adds six of those per file plus the root tree entry, the
// decoded root entry, its own tree path, the directory table twice and the
// cache-tree extension.
func TestWorktreeChargesEachPathHolding(t *testing.T) {
	base := minBudget(t, shaped(t, 4, 4))
	if got := minBudget(t, shaped(t, 4, 12)) - base; got != 3*7*8 {
		t.Fatalf("file names 8 bytes longer raised the floor by %d, want %d", got, 3*7*8)
	}
	if got := minBudget(t, shaped(t, 12, 4)) - base; got != 21*8 {
		t.Fatalf("a directory name 8 bytes longer raised the floor by %d, want %d", got, 21*8)
	}
}

// The reason for the refusal is named at every stage of the walk: lowering the
// budget one byte at a time visits the stages in order, and the one that holds
// the index file's size leaves no budget for the entries, so the parser is
// refused with the smallest bound it can be given.
func TestWorktreeIndexEntriesAreRefusedOnTheLastByte(t *testing.T) {
	dir := wtRepo(t)
	floor := minBudget(t, dir)
	first := int64(-1)
	for b := int64(1); b < floor; b++ {
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		if err != nil && strings.Contains(err.Error(), "would hold more than") {
			first = b
			wantErr(t, err, "more than 1 bytes")
			break
		}
	}
	if first < 0 {
		t.Fatal("the index entries were never refused as holding more than the budget")
	}
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: first - 1})
	wantErr(t, err, "reading the index would pass the total")
}

// What is packed-refs is charged byte for byte, in the repository and in a
// submodule.
func TestWorktreeChargesPackedRefsByTheByte(t *testing.T) {
	plain := wtRepo(t)
	git(t, plain, "pack-refs", "--all", "--prune")
	base := minBudget(t, plain)

	padded := wtRepo(t)
	git(t, padded, "pack-refs", "--all", "--prune")
	pr := filepath.Join(padded, ".git", "packed-refs")
	old, err := os.ReadFile(pr)
	if err != nil {
		t.Fatal(err)
	}
	const pad = 4096
	// Names the same ref again with a longer hash-free comment tail: the
	// header line is the one place a reader accepts free text.
	lines := strings.SplitN(string(old), "\n", 2)
	write(t, pr, lines[0]+strings.Repeat(" ", pad)+"\n"+lines[1])
	if got := minBudget(t, padded) - base; got != pad {
		t.Fatalf("%d more bytes of packed-refs raised the floor by %d", pad, got)
	}
}

func TestWorktreeChargesSubmodulePackedRefsByTheByte(t *testing.T) {
	mk := func(pad int) string {
		dir := sharedModuleRepo(t, 1, 16)
		mod := filepath.Join(dir, ".git", "modules", "x")
		git(t, mod, "pack-refs", "--all", "--prune")
		if pad > 0 {
			pr := filepath.Join(mod, "packed-refs")
			old, err := os.ReadFile(pr)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.SplitN(string(old), "\n", 2)
			write(t, pr, lines[0]+strings.Repeat(" ", pad)+"\n"+lines[1])
		}
		return dir
	}
	base := minBudget(t, mk(0))
	if got := minBudget(t, mk(2048)) - base; got != 2048 {
		t.Fatalf("2048 more bytes of submodule packed-refs raised the floor by %d", got)
	}
}

// A file longer by a known amount costs that much more to compare.
func TestWorktreeChargesFileSizeByTheByte(t *testing.T) {
	mk := func(extra int) string {
		dir := wtRepo(t)
		write(t, filepath.Join(dir, "a.txt"), "alpha\n"+strings.Repeat("z", extra))
		return dir
	}
	base := minBudget(t, mk(0))
	if got := minBudget(t, mk(3000)) - base; got != 3000 {
		t.Fatalf("3000 more bytes of file raised the floor by %d", got)
	}
}

// A longer branch name lengthens HEAD, which is a ref file read under the
// budget.
func TestWorktreeChargesTheHEADFile(t *testing.T) {
	mk := func(name string) string {
		dir := wtRepo(t)
		git(t, dir, "branch", "-m", name)
		return dir
	}
	base := minBudget(t, mk("m"))
	if got := minBudget(t, mk("m"+strings.Repeat("n", 40))) - base; got != 40 {
		t.Fatalf("a branch name 40 bytes longer raised the floor by %d", got)
	}
}

// idxSize is the size of the only pack index under gitdir.
func idxSize(t *testing.T, gitdir string) int64 {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(gitdir, "objects", "pack", "*.idx"))
	if err != nil || len(m) != 1 {
		t.Fatalf("want one pack index under %s, got %v (%v)", gitdir, m, err)
	}
	fi, err := os.Stat(m[0])
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// The index of every pack is held in memory, so it is charged to the budget
// in full, the one of a submodule's store as much as the top one.
func TestWorktreeChargesPackIndexesByTheByte(t *testing.T) {
	loose := minBudget(t, wtRepo(t))
	packed := wtRepo(t)
	git(t, packed, "repack", "-adq")
	if got, want := minBudget(t, packed)-loose, idxSize(t, filepath.Join(packed, ".git")); got != want {
		t.Fatalf("a pack index of %d bytes raised the floor by %d", want, got)
	}
	// and the budget bounds what is read of it, not only what is charged after
	_, err := wtCheck(t, packed, gitproto.WorktreeOptions{MaxTotalBytes: 500})
	wantErr(t, err, "bound is")
}

// The pack indexes are charged as soon as the store is open, before the commit
// is read: with room for the indexes and one byte more, it is the commit read
// that is refused, not a later step.
func TestWorktreeChargesPackIndexesBeforeTheCommitIsRead(t *testing.T) {
	packed := wtRepo(t)
	git(t, packed, "repack", "-adq")
	n := idxSize(t, filepath.Join(packed, ".git"))
	// the smallest budget that opens the store: what is charged before it, and
	// the indexes, with nothing left for an object.
	var err error
	budget := n
	for ; budget < n+4096; budget++ {
		_, err = wtCheck(t, packed, gitproto.WorktreeOptions{MaxTotalBytes: budget})
		if err != nil && !strings.Contains(err.Error(), "object store") {
			break
		}
	}
	wantErr(t, err, "reading a commit would pass the total of")
	if strings.Contains(err.Error(), "a tree") {
		t.Fatalf("budget %d: the commit was read before the pack indexes were charged: %v", budget, err)
	}
}

// The commit object is charged by the byte: a message longer by 300 bytes, with
// the same tree, raises the smallest budget that answers by exactly 300.
func TestWorktreeChargesTheCommitByTheByte(t *testing.T) {
	dir := wtRepo(t)
	before := minBudget(t, dir)
	git(t, dir, "commit", "--amend", "-q", "-m", strings.Repeat("m", 300))
	short := minBudget(t, dir)
	git(t, dir, "commit", "--amend", "-q", "-m", strings.Repeat("m", 600))
	long := minBudget(t, dir)
	if got := long - short; got != 300 {
		t.Fatalf("300 more bytes of commit message raised the floor by %d (floor %d before the amend)", got, before)
	}
}

// A tree that is read but does not fit is refused by the charge of its own
// bytes, not by the charge of its decoded entries that comes next: lowering the
// budget one byte at a time, one budget leaves exactly one byte too few for the
// tree, and the refusal there names "a tree" and the budget alone (the read's
// own refusal also names the object bound).
func TestWorktreeRefusesATreeThatWasReadButDoesNotFit(t *testing.T) {
	dir := wtRepo(t)
	floor := minBudget(t, dir)
	const want = "reading a tree would pass the total of "
	found := false
	for b := int64(1); b < floor; b++ {
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		if err == nil {
			t.Fatalf("budget %d, below the floor %d, was answered", b, floor)
		}
		msg := err.Error()
		if strings.Contains(msg, want) && strings.HasSuffix(msg, fmt.Sprintf("%d bytes (MaxTotalBytes)", b)) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no budget below the floor was refused by the charge of a tree's own bytes")
	}
}

// The commit likewise: the read is bounded at one byte past what remains, so a
// budget one byte short of the commit reads it whole, and only the charge of its
// bytes refuses it, naming the budget and no object bound.
func TestWorktreeRefusesACommitThatWasReadButDoesNotFit(t *testing.T) {
	dir := wtRepo(t)
	floor := minBudget(t, dir)
	const want = "reading a commit would pass the total of "
	found := false
	for b := int64(1); b < floor; b++ {
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		if err == nil {
			t.Fatalf("budget %d, below the floor %d, was answered", b, floor)
		}
		msg := err.Error()
		if strings.Contains(msg, want) && strings.HasSuffix(msg, fmt.Sprintf("%d bytes (MaxTotalBytes)", b)) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no budget below the floor was refused by the charge of the commit's own bytes")
	}
}

// The pack indexes the store holds are charged as soon as it opens, so the
// reads that follow start from the budget that remains. A store that reports
// more than the budget leaves is refused there, by that charge, and the refusal
// names the pack indexes.
func TestWorktreeRefusesPackIndexesThatDoNotFitAsSoonAsTheStoreOpens(t *testing.T) {
	dir := wtRepo(t)
	floor := minBudget(t, dir)
	// Only the first report is too large: the charge after the walk would be
	// within the budget, so only the first refusal can answer.
	calls := 0
	gitproto.SeamIdxBytes(t, func(s *odb.Store) int64 {
		calls++
		if calls == 1 {
			return floor + 1<<20
		}
		return s.IdxBytes()
	})
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: floor})
	if err == nil {
		t.Fatal("a store holding more pack index bytes than the budget was answered")
	}
	if !strings.Contains(err.Error(), "pack indexes") {
		t.Fatalf("the refusal does not name the pack indexes: %v", err)
	}
}

// A pack that appears while the trees are read (a concurrent repack) has its
// index loaded then, not when the store opened: it is charged after the walk,
// and a budget one byte short of everything else plus that index is refused.
func TestWorktreeChargesAPackIndexLoadedDuringTheWalk(t *testing.T) {
	ref := wtRepo(t)
	git(t, ref, "repack", "-adq")
	n := idxSize(t, filepath.Join(ref, ".git"))
	dir := wtRepo(t)
	floor := minBudget(t, dir) // loose: no index charged at all
	once := new(sync.Once)
	gitproto.SeamDecodeTree(t, func(b []byte) (*objects.TreeObject, error) {
		once.Do(func() { git(t, dir, "repack", "-adq") })
		return objects.DecodeTree(b)
	})
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: floor + n}); err != nil {
		t.Fatalf("floor plus the index %d must hold: %v", n, err)
	}
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: floor + n - 1})
	wantErr(t, err, "would pass the total of")
	// and some budget is refused by that charge itself, naming the indexes:
	// the one that holds what was read before it but not the index.
	// Each try gets a fresh loose repository, since the repack happens once.
	var named bool
	// The budgets the charge refuses form an interval n bytes wide, so a step
	// of n/2 cannot jump over it.
	for b := floor + n - 1; b > 0 && !named; b -= n / 2 {
		d := wtRepo(t)
		once = new(sync.Once)
		dir = d
		_, err = wtCheck(t, d, gitproto.WorktreeOptions{MaxTotalBytes: b})
		named = err != nil && strings.Contains(err.Error(), "pack indexes")
	}
	if !named {
		t.Fatalf("no budget below %d was refused by the charge of the pack index (last error: %v)", floor+n, err)
	}
}

// What a decoded tree holds beyond its own bytes is charged, and a budget that
// covers everything read before it but not that charge is refused by it, with
// the charge named.
func TestWorktreeRefusesTheDecodedTreeEntriesByName(t *testing.T) {
	dir := wtRepo(t)
	floor := minBudget(t, dir)
	var named bool
	var err error
	// each decoded tree is charged at least one entry's cost (64 bytes), so a
	// step of 8 cannot jump over the interval its refusal covers
	for b := floor; b > 0 && !named; b -= 8 {
		_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		named = err != nil && strings.Contains(err.Error(), "decoded tree entries")
	}
	if !named {
		t.Fatalf("no budget up to %d was refused by the charge of the decoded entries (last error: %v)", floor, err)
	}
}

// A budget the config alone passes is refused as a budget, not reported as a
// ref storage that is not the files backend.
func TestWorktreeConfigRefusalIsABudgetRefusal(t *testing.T) {
	dir := wtRepo(t)
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: 1})
	wantErr(t, err, "reading the config would pass the total of 1 bytes")
	if strings.Contains(err.Error(), "files backend") {
		t.Fatalf("a budget refusal was reported as a backend mismatch: %v", err)
	}
}

func TestWorktreeChargesSubmodulePackIndexesByTheByte(t *testing.T) {
	loose := minBudget(t, sharedModuleRepo(t, 1, 16))
	dir := sharedModuleRepo(t, 1, 16)
	mod := filepath.Join(dir, ".git", "modules", "x")
	git(t, mod, "repack", "-adq")
	if got, want := minBudget(t, dir)-loose, idxSize(t, mod); got != want {
		t.Fatalf("a submodule pack index of %d bytes raised the floor by %d", want, got)
	}
}

// gitfileInfo is what a stat of a submodule's `.git` returns in the tests
// below: the real file's, with the mode and size replaced.
type gitfileInfo struct {
	fs.FileInfo
	mode fs.FileMode
	size int64
}

func (g gitfileInfo) Mode() fs.FileMode { return g.mode }
func (g gitfileInfo) Size() int64       { return g.size }

// judgeGitfile makes the handle of any file named .git answer with fn's verdict.
func judgeGitfile(t *testing.T, fn func(fs.FileInfo) (fs.FileInfo, error)) {
	t.Helper()
	gitproto.SeamStatFile(t, func(f *os.File) (fs.FileInfo, error) {
		fi, err := f.Stat()
		if err == nil && !fi.IsDir() && filepath.Base(f.Name()) == ".git" {
			return fn(fi)
		}
		return fi, err
	})
}

// Every way the gitfile read for the narrower confinement can be refused says
// so, next to the confinement error it was meant to resolve.
func TestWorktreeGitfileRefusalsAreNamed(t *testing.T) {
	const usable = "usable size"
	cases := []struct {
		name string
		do   func(t *testing.T, wt string)
	}{
		{"larger than the bound", func(t *testing.T, wt string) {
			gitfile := filepath.Join(wt, "sub", ".git")
			b, err := os.ReadFile(gitfile)
			if err != nil {
				t.Fatal(err)
			}
			write(t, gitfile, string(b)+strings.Repeat("\n", 5000))
		}},
		{"not a regular file", func(t *testing.T, wt string) {
			judgeGitfile(t, func(fi fs.FileInfo) (fs.FileInfo, error) {
				return gitfileInfo{fi, fs.ModeNamedPipe, 10}, nil
			})
		}},
		{"grows after the stat", func(t *testing.T, wt string) {
			gitfile := filepath.Join(wt, "sub", ".git")
			b, err := os.ReadFile(gitfile)
			if err != nil {
				t.Fatal(err)
			}
			write(t, gitfile, string(b)+strings.Repeat("\n", 5000))
			judgeGitfile(t, func(fi fs.FileInfo) (fs.FileInfo, error) {
				return gitfileInfo{fi, fi.Mode(), 10}, nil
			})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wt, _ := separateTop(t)
			c.do(t, wt)
			_, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
			if !errors.Is(err, repo.ErrConfined) {
				t.Fatalf("the confinement error is lost: %v", err)
			}
			wantErr(t, err, "its gitfile:")
			wantErr(t, err, usable)
		})
	}
}

// A gitfile whose handle cannot be stated is refused with the reason the system
// gives, not as a file of the wrong size.
func TestWorktreeGitfileStatErrorIsReported(t *testing.T) {
	wt, _ := separateTop(t)
	errStat := errors.New("stat refused")
	judgeGitfile(t, func(fs.FileInfo) (fs.FileInfo, error) { return nil, errStat })
	_, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if !errors.Is(err, repo.ErrConfined) {
		t.Fatalf("the confinement error is lost: %v", err)
	}
	wantErr(t, err, "its gitfile: stat refused")
}

// A gitfile that cannot be read is an error carrying the reason.
func TestWorktreeUnreadableGitfileIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("modes are not enforced")
	}
	wt, _ := separateTop(t)
	gitfile := filepath.Join(wt, "sub", ".git")
	if err := os.Chmod(gitfile, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitfile, 0o644) })
	_, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if err == nil {
		t.Fatal("a gitfile that cannot be read was accepted")
	}
	wantErr(t, err, "permission denied")
}

// Somewhere between "nothing fits" and "everything fits" the budget runs out
// while reading the HEAD file, and while holding the index entries: each is
// refused under its own name.
func TestWorktreeBudgetRunsOutInTheRefFileAndInTheIndexEntries(t *testing.T) {
	dir := wtRepo(t)
	floor := minBudget(t, dir)
	whats := []string{"reading a ref file would pass", "reading the index entries would pass"}
	seen := map[string]bool{}
	for b := int64(1); b < floor; b++ {
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		if err == nil {
			continue
		}
		for _, what := range whats {
			if strings.Contains(err.Error(), what) {
				seen[what] = true
			}
		}
	}
	for _, what := range whats {
		if !seen[what] {
			t.Errorf("no budget below the floor was refused with %q", what)
		}
	}
}

// A packed-refs that is one byte more than what is left is read whole and
// refused by the charge, under that name.
func TestWorktreePackedRefsOneByteOverIsRefusedByTheCharge(t *testing.T) {
	dir := wtRepo(t)
	git(t, dir, "pack-refs", "--all", "--prune")
	floor := minBudget(t, dir)
	for b := int64(1); b < floor; b++ {
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b})
		if err != nil && strings.Contains(err.Error(), "reading packed-refs would pass") {
			return
		}
	}
	t.Error("no budget below the floor was refused by the packed-refs charge")
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read refused") }

// A gitfile that cannot be read to the end is refused, with the reason.
func TestWorktreeGitfileReadErrorIsReported(t *testing.T) {
	wt, _ := separateTop(t)
	gitproto.SeamOpenRepo(t, func(p string, _ repo.Options) (*repo.Repository, error) {
		return nil, fmt.Errorf("%s: %w", p, repo.ErrConfined)
	})
	gitproto.SeamBody(t, func(r io.Reader) io.Reader {
		if f, ok := r.(*os.File); ok && filepath.Base(f.Name()) == ".git" {
			return failingReader{}
		}
		return r
	})
	_, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if !errors.Is(err, repo.ErrConfined) {
		t.Fatalf("the confinement error is lost: %v", err)
	}
	wantErr(t, err, "its gitfile:")
	wantErr(t, err, "read refused")
}

// A gitfile that cannot be opened is refused with the reason it gives.
func TestWorktreeGitfileOpenErrorIsReported(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("modes are not enforced")
	}
	wt, _ := separateTop(t)
	gitfile := filepath.Join(wt, "sub", ".git")
	if err := os.Chmod(gitfile, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitfile, 0o644) })
	gitproto.SeamOpenRepo(t, func(p string, _ repo.Options) (*repo.Repository, error) {
		return nil, fmt.Errorf("%s: %w", p, repo.ErrConfined)
	})
	_, err := wtCheck(t, wt, gitproto.WorktreeOptions{})
	if !errors.Is(err, repo.ErrConfined) {
		t.Fatalf("the confinement error is lost: %v", err)
	}
	wantErr(t, err, "permission denied")
}

// A directory of the work tree that cannot be opened is an error, not an empty
// directory.
func TestWorktreeUnopenableDirectoryIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("modes are not enforced")
	}
	dir := wtRepo(t)
	d := filepath.Join(dir, "closed")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "u.txt"), "u")
	if err := os.Chmod(d, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(d, 0o755) })
	_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err == nil {
		t.Fatal("a directory that cannot be opened was passed over")
	}
	wantErr(t, err, "permission denied")
}
