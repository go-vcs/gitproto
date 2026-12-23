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
	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// submoduleRepo is wtRepo with a real submodule "mod" (its repository is a
// gitdir file pointing into the top .git/modules).
func submoduleRepo(t *testing.T) string {
	t.Helper()
	dir := wtRepo(t)
	src := wtRepo(t)
	git(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", src, "mod")
	git(t, dir, "commit", "-qam", "add submodule")
	return dir
}

func openTop(t *testing.T, dir string, o repo.Options) *repo.Repository {
	t.Helper()
	o.WorkTree = dir
	r, err := repo.Open(filepath.Join(dir, ".git"), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestWorktreeSubmoduleRefusesEscapes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	outside := wtRepo(t) // a repository the check must never read

	t.Run(".git is a symbolic link", func(t *testing.T) {
		dir := submoduleRepo(t)
		gf := filepath.Join(dir, "mod", ".git")
		if err := os.Remove(gf); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, ".git"), gf); err != nil {
			t.Fatal(err)
		}
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "symbolic link")
		if st != nil {
			t.Fatalf("a status came with the error: %+v", st)
		}
	})
	t.Run("a gitdir file that leaves the work tree", func(t *testing.T) {
		dir := submoduleRepo(t)
		write(t, filepath.Join(dir, "mod", ".git"), "gitdir: "+filepath.Join(outside, ".git")+"\n")
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if !errors.Is(err, repo.ErrConfined) {
			t.Fatalf("err = %v, want ErrConfined", err)
		}
		if st != nil {
			t.Fatalf("a status came with the error: %+v", st)
		}
	})
	t.Run("a gitdir file that climbs out with ..", func(t *testing.T) {
		dir := submoduleRepo(t)
		rel, err := filepath.Rel(filepath.Join(dir, "mod"), filepath.Join(outside, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "mod", ".git"), "gitdir: "+filepath.ToSlash(rel)+"\n")
		_, err = wtCheck(t, dir, gitproto.WorktreeOptions{})
		if !errors.Is(err, repo.ErrConfined) {
			t.Fatalf("err = %v, want ErrConfined", err)
		}
	})
	t.Run("the submodule directory reached through a symbolic link", func(t *testing.T) {
		dir := submoduleRepo(t)
		if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "d", "mod")); err != nil {
			t.Fatal(err)
		}
		r := openTop(t, dir, repo.Options{SkipOwnership: true})
		wantErr(t, gitproto.OpenSubmodule(t, r, gitproto.WorktreeOptions{}, "d/mod"), "symbolic link")
		// the top work tree itself may be a link: it is the caller's
		link := filepath.Join(t.TempDir(), "top")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		r = openTop(t, link, repo.Options{SkipOwnership: true})
		if err := gitproto.OpenSubmodule(t, r, gitproto.WorktreeOptions{}, "mod"); err != nil {
			t.Fatalf("a work tree reached through a caller's link: %v", err)
		}
	})
	t.Run("the directory is swapped while the repository opens", func(t *testing.T) {
		dir := submoduleRepo(t)
		gitproto.SeamOpenRepo(t, func(gitDir string, o repo.Options) (*repo.Repository, error) {
			sub, err := repo.Open(gitDir, o)
			if err != nil {
				return nil, err
			}
			moved := filepath.Join(filepath.Dir(o.WorkTree), "moved-"+filepath.Base(o.WorkTree))
			if err := os.Rename(o.WorkTree, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, o.WorkTree); err != nil {
				t.Fatal(err)
			}
			return sub, nil
		})
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "changed while it was opened")
	})
}

func TestWorktreeSubmoduleKeepsTheCallersOptions(t *testing.T) {
	dir := submoduleRepo(t)
	var got repo.Options
	var calls int
	gitproto.SeamOpenRepo(t, func(gitDir string, o repo.Options) (*repo.Repository, error) {
		got = o
		calls++
		return repo.Open(gitDir, o)
	})
	top, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	caller := repo.Options{
		SkipOwnership: true,
		NoHops:        false,
		TrustedUIDs:   []uint32{4242},
		CommonDir:     "/does/not/exist",
		ObjectsDir:    "/does/not/exist",
		Confine:       top,
		Limits:        repo.Limits{MaxSmallFile: 5000, MaxConfigBytes: 1 << 20},
	}
	topOpt := caller
	topOpt.CommonDir, topOpt.ObjectsDir = "", ""
	r := openTop(t, dir, topOpt)
	st, err := safeCheck(t, context.Background(), r, gitproto.WorktreeOptions{Repo: caller})
	if err != nil || !st.Clean() {
		t.Fatalf("%v %+v", err, st)
	}
	if calls != 1 {
		t.Fatalf("%d submodules opened, want 1", calls)
	}
	if !got.SkipOwnership || len(got.TrustedUIDs) != 1 || got.TrustedUIDs[0] != 4242 ||
		got.Limits.MaxSmallFile != 5000 || got.Limits.MaxConfigBytes != 1<<20 {
		t.Fatalf("the caller's options were dropped: %+v", got)
	}
	if got.WorkTree != filepath.Join(top, "mod") || got.Confine != top || got.CommonDir != "" || got.ObjectsDir != "" {
		t.Fatalf("WorkTree %q Confine %q CommonDir %q ObjectsDir %q", got.WorkTree, got.Confine, got.CommonDir, got.ObjectsDir)
	}
}

// A limit of the caller's reaches the submodule: a configuration bigger than it
// is refused there too.
func TestWorktreeSubmoduleHonoursTheCallersLimits(t *testing.T) {
	dir := submoduleRepo(t)
	st, err := safeCheck(t, context.Background(),
		openTop(t, dir, repo.Options{SkipOwnership: true}),
		gitproto.WorktreeOptions{Repo: repo.Options{SkipOwnership: true, Limits: repo.Limits{MaxConfigBytes: 8}}})
	if !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("err = %v (%+v), want packfile.ErrLimit", err, st)
	}
}

func TestWorktreeIgnoreUntrackedSeesTopRelativePaths(t *testing.T) {
	dir := submoduleRepo(t)
	write(t, filepath.Join(dir, "mod", "junk.tmp"), "x")
	if err := os.MkdirAll(filepath.Join(dir, "mod", "deep", "er"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "mod", "deep", "er", "z"), "z")
	var seen []string
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{IgnoreUntracked: func(rel string) bool {
		seen = append(seen, rel)
		return rel == "mod/junk.tmp" || rel == "mod/deep"
	}})
	if err != nil || !st.Clean() {
		t.Fatalf("%v %+v (asked about %v)", err, st, seen)
	}
	for _, s := range seen {
		if s == "junk.tmp" || s == "deep" || s == "deep/er" || s == "deep/er/z" {
			t.Fatalf("asked about %q, which is not relative to the top work tree: %v", s, seen)
		}
	}
	if len(seen) == 0 {
		t.Fatal("never asked")
	}
}

func TestWorktreeTotalBytesBudget(t *testing.T) {
	dir := wtRepo(t)
	// what is read from disk, at the least: the index is charged as it decodes
	// as well, so the smallest budget that passes is more than this
	floor := objectBytes(t, dir) + fileSize(t, filepath.Join(dir, ".git", "index")) + wtFilesBytes()
	need := minBudget(t, dir)
	if need < floor {
		t.Fatalf("a budget of %d passed, under the %d bytes read", need, floor)
	}
	// the smallest passing total is enough, one byte less is not
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: need})
	if err != nil || !st.Clean() {
		t.Fatalf("the exact total: %v %+v", err, st)
	}
	_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: need - 1})
	wantErr(t, err, "MaxTotalBytes")
	// the index counts: some budget below the total is refused at the index
	// file, before any work tree file is read
	for b := int64(0); b < need; b += 4 {
		if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: b}); err != nil && strings.Contains(err.Error(), "the index") {
			return
		}
	}
	t.Fatal("no budget was refused at the index file")
}

func fileSize(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// wtFilesBytes is what wtRepo's tracked files and symlink target add up to:
// a.txt 6, sub/b.txt 5, run.sh 10 and, where there are symlinks, "a.txt" 5.
func wtFilesBytes() int64 {
	if runtime.GOOS == "windows" {
		return 21
	}
	return 26
}

func TestWorktreeTotalBytesIsSharedWithSubmodules(t *testing.T) {
	dir := submoduleRepo(t)
	// both repositories together: the top index, its files (and .gitmodules),
	// the submodule index and its files
	floor := objectBytes(t, dir) + fileSize(t, filepath.Join(dir, ".git", "index")) +
		fileSize(t, filepath.Join(dir, ".gitmodules")) + wtFilesBytes() +
		objectBytes(t, filepath.Join(dir, "mod")) +
		fileSize(t, filepath.Join(dir, ".git", "modules", "mod", "index")) + wtFilesBytes()
	need := minBudget(t, dir)
	if need < floor {
		t.Fatalf("a budget of %d passed, under the %d bytes of both repositories", need, floor)
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: need})
	if err != nil || !st.Clean() {
		t.Fatalf("the exact total: %v %+v", err, st)
	}
	// a budget restarted for the submodule would accept this
	_, err = wtCheck(t, dir, gitproto.WorktreeOptions{MaxTotalBytes: need - 1})
	wantErr(t, err, "MaxTotalBytes")
}
