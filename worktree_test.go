package gitproto_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// wtRepo builds a repository with real git (a fixture builder only) holding
// a.txt, sub/b.txt, run.sh (executable) and a symlink ln -> a.txt, committed.
func wtRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "a.txt"), "alpha\n")
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "sub", "b.txt"), "beta\n")
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("a.txt", filepath.Join(dir, "ln")); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "c1")
	return dir
}

func wtCheck(t *testing.T, dir string, opt gitproto.WorktreeOptions) (*gitproto.WorktreeStatus, error) {
	t.Helper()
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	return safeCheck(t, context.Background(), r, opt)
}

// safeCheck is CheckWorktree for a test, with a panic turned into a failed
// assertion. A guard that is missing must show up as a wrong answer on the test
// that exercises it: a crash after the guard is luck, and a crash ends the whole
// test binary before any other assertion is reported.
func safeCheck(t *testing.T, ctx context.Context, r *repo.Repository, opt gitproto.WorktreeOptions) (st *gitproto.WorktreeStatus, err error) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("CheckWorktree panicked instead of answering: %v", p)
		}
	}()
	return gitproto.CheckWorktree(ctx, r, opt)
}

func wantKinds(t *testing.T, st *gitproto.WorktreeStatus, err error, want map[string]gitproto.DiffKind) {
	t.Helper()
	if err != nil {
		t.Fatalf("CheckWorktree: %v", err)
	}
	got := map[string]gitproto.DiffKind{}
	for _, d := range st.Differences {
		got[d.Path] = d.Kind
	}
	if len(got) != len(want) {
		t.Fatalf("differences = %v, want %v", st.Differences, want)
	}
	for p, k := range want {
		if got[p] != k {
			t.Fatalf("differences = %v, want %v", st.Differences, want)
		}
	}
}

func TestWorktreeClean(t *testing.T) {
	dir := wtRepo(t)
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("clean repo: %v %+v", err, st)
	}
	if st.Head.String() != git(t, dir, "rev-parse", "HEAD") {
		t.Fatalf("head %s", st.Head)
	}
}

func TestWorktreeDirty(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(t *testing.T, dir string)
		want  map[string]gitproto.DiffKind
		posix bool
	}{
		{"modified", func(t *testing.T, d string) { write(t, filepath.Join(d, "a.txt"), "ALPHA\n") },
			map[string]gitproto.DiffKind{"a.txt": gitproto.DiffModified}, false},
		{"same size modified", func(t *testing.T, d string) { write(t, filepath.Join(d, "a.txt"), "alphb\n") },
			map[string]gitproto.DiffKind{"a.txt": gitproto.DiffModified}, false},
		{"untracked", func(t *testing.T, d string) { write(t, filepath.Join(d, "new.txt"), "x") },
			map[string]gitproto.DiffKind{"new.txt": gitproto.DiffUntracked}, false},
		{"untracked in dir", func(t *testing.T, d string) { write(t, filepath.Join(d, "sub", "n"), "x") },
			map[string]gitproto.DiffKind{"sub/n": gitproto.DiffUntracked}, false},
		{"missing", func(t *testing.T, d string) { _ = os.Remove(filepath.Join(d, "a.txt")) },
			map[string]gitproto.DiffKind{"a.txt": gitproto.DiffMissing}, false},
		{"dir for file", func(t *testing.T, d string) {
			_ = os.Remove(filepath.Join(d, "a.txt"))
			_ = os.Mkdir(filepath.Join(d, "a.txt"), 0o755)
		}, map[string]gitproto.DiffKind{"a.txt": gitproto.DiffType}, false},
		{"staged", func(t *testing.T, d string) {
			write(t, filepath.Join(d, "a.txt"), "staged\n")
			git(t, d, "add", "a.txt")
		}, map[string]gitproto.DiffKind{"a.txt": gitproto.DiffStaged}, false},
		{"staged new", func(t *testing.T, d string) {
			write(t, filepath.Join(d, "n"), "n")
			git(t, d, "add", "n")
		}, map[string]gitproto.DiffKind{"n": gitproto.DiffStaged}, false},
		{"staged removal", func(t *testing.T, d string) { git(t, d, "rm", "-q", "a.txt") },
			map[string]gitproto.DiffKind{"a.txt": gitproto.DiffStaged}, false},
		{"intent to add", func(t *testing.T, d string) {
			write(t, filepath.Join(d, "n"), "")
			git(t, d, "add", "-N", "n")
		}, map[string]gitproto.DiffKind{"n": gitproto.DiffStaged}, false},
		{"exec bit", func(t *testing.T, d string) { _ = os.Chmod(filepath.Join(d, "run.sh"), 0o644) },
			map[string]gitproto.DiffKind{"run.sh": gitproto.DiffModified}, true},
		{"symlink target", func(t *testing.T, d string) {
			_ = os.Remove(filepath.Join(d, "ln"))
			_ = os.Symlink("sub/b.txt", filepath.Join(d, "ln"))
		}, map[string]gitproto.DiffKind{"ln": gitproto.DiffModified}, true},
		{"symlink for file", func(t *testing.T, d string) {
			_ = os.Remove(filepath.Join(d, "a.txt"))
			_ = os.Symlink("sub/b.txt", filepath.Join(d, "a.txt"))
		}, map[string]gitproto.DiffKind{"a.txt": gitproto.DiffType}, true},
		{"skip-worktree", func(t *testing.T, d string) { git(t, d, "update-index", "--skip-worktree", "a.txt") },
			map[string]gitproto.DiffKind{"a.txt": gitproto.DiffHidden}, false},
		{"assume-unchanged", func(t *testing.T, d string) { git(t, d, "update-index", "--assume-unchanged", "a.txt") },
			map[string]gitproto.DiffKind{"a.txt": gitproto.DiffHidden}, false},
		{"gitignored file is untracked", func(t *testing.T, d string) {
			write(t, filepath.Join(d, ".git", "info", "exclude"), "*.log\n")
			write(t, filepath.Join(d, "x.log"), "x")
		}, map[string]gitproto.DiffKind{"x.log": gitproto.DiffUntracked}, false},
		{"fifo", func(t *testing.T, d string) {
			p := filepath.Join(d, "a.txt")
			_ = os.Remove(p)
			if err := mkfifo(p); err != nil {
				t.Skip("mkfifo:", err)
			}
		}, map[string]gitproto.DiffKind{"a.txt": gitproto.DiffType}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.posix && runtime.GOOS == "windows" {
				t.Skip("posix semantics")
			}
			dir := wtRepo(t)
			c.edit(t, dir)
			st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
			wantKinds(t, st, err, c.want)
		})
	}
}

func TestWorktreeUnmerged(t *testing.T) {
	dir := wtRepo(t)
	git(t, dir, "checkout", "-q", "-b", "side")
	write(t, filepath.Join(dir, "a.txt"), "side\n")
	git(t, dir, "commit", "-qam", "side")
	git(t, dir, "checkout", "-q", "main")
	write(t, filepath.Join(dir, "a.txt"), "main\n")
	git(t, dir, "commit", "-qam", "main")
	c := exec.Command("git", "merge", "side")
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
	_ = c.Run() // conflicts: exit 1
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range st.Differences {
		if d.Path == "a.txt" && d.Kind == gitproto.DiffUnmerged {
			found = true
		}
	}
	if !found {
		t.Fatalf("no unmerged: %+v", st.Differences)
	}
}

func TestWorktreeIndexVariants(t *testing.T) {
	for _, cfg := range [][]string{
		{"index.version=4"},
		{"index.version=3"},
		{"feature.manyFiles=true"},
		{"index.skipHash=true"},
		{"core.splitIndex=false"},
	} {
		t.Run(strings.Join(cfg, ","), func(t *testing.T) {
			dir := wtRepo(t)
			k, v, _ := strings.Cut(cfg[0], "=")
			git(t, dir, "config", k, v)
			git(t, dir, "update-index", "--force-write-index")
			git(t, dir, "add", "-A")
			st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
			if err != nil || !st.Clean() {
				t.Fatalf("%v %+v", err, st)
			}
		})
	}
}

func TestWorktreeRefusesSplitIndex(t *testing.T) {
	dir := wtRepo(t)
	git(t, dir, "config", "core.splitIndex", "true")
	git(t, dir, "update-index", "--split-index")
	write(t, filepath.Join(dir, "a.txt"), "changed\n")
	git(t, dir, "add", "a.txt")
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("split index accepted")
	}
}

func TestWorktreeHeadForms(t *testing.T) {
	t.Run("packed refs", func(t *testing.T) {
		dir := wtRepo(t)
		git(t, dir, "pack-refs", "--all", "--prune")
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if err != nil || !st.Clean() {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("detached", func(t *testing.T) {
		dir := wtRepo(t)
		git(t, dir, "checkout", "-q", "--detach")
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if err != nil || !st.Clean() {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("unborn", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git")
		}
		dir := t.TempDir()
		git(t, dir, "init", "-q", "-b", "main")
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if !errors.Is(err, gitproto.ErrUnbornHead) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("linked worktree", func(t *testing.T) {
		dir := wtRepo(t)
		lw := filepath.Join(t.TempDir(), "lw")
		git(t, dir, "worktree", "add", "-q", "-b", "other", lw)
		r, err := repo.Open(filepath.Join(lw, ".git"), repo.Options{WorkTree: lw, SkipOwnership: true})
		if err != nil {
			t.Skip("linked worktree not openable:", err)
		}
		defer r.Close()
		st, err := safeCheck(t, context.Background(), r, gitproto.WorktreeOptions{})
		if err != nil || !st.Clean() {
			t.Fatalf("%v %+v", err, st)
		}
	})
}

func TestWorktreeIgnoreUntracked(t *testing.T) {
	dir := wtRepo(t)
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "bin", "tool"), "x")
	write(t, filepath.Join(dir, "other"), "x")
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{IgnoreUntracked: func(rel string) bool { return rel == "bin" }})
	wantKinds(t, st, err, map[string]gitproto.DiffKind{"other": gitproto.DiffUntracked})
}

func TestWorktreeTruncated(t *testing.T) {
	dir := wtRepo(t)
	for _, n := range []string{"u1", "u2", "u3"} {
		write(t, filepath.Join(dir, n), "x")
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxDifferences: 2})
	if err != nil || st.Clean() || !st.Truncated || len(st.Differences) != 2 {
		t.Fatalf("%v %+v", err, st)
	}
}

func TestWorktreeSymlinkedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	dir := wtRepo(t)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "b.txt"), "beta\n") // same content as sub/b.txt
	if err := os.RemoveAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Clean() {
		t.Fatal("a symlinked parent was followed and the tree called clean")
	}
	for _, d := range st.Differences {
		if d.Path == "sub/b.txt" && d.Kind != gitproto.DiffType {
			t.Fatalf("kind %s", d.Kind)
		}
	}
}

func TestWorktreeSubmodule(t *testing.T) {
	dir := wtRepo(t)
	subsrc := wtRepo(t)
	git(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subsrc, "mod")
	git(t, dir, "commit", "-qam", "add submodule")
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("clean submodule: %v %+v", err, st)
	}
	write(t, filepath.Join(dir, "mod", "a.txt"), "dirty\n")
	st, err = wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || st.Clean() {
		t.Fatalf("dirty submodule: %v %+v", err, st)
	}
	if st.Differences[0].Path != "mod/a.txt" || st.Differences[0].Kind != gitproto.DiffModified {
		t.Fatalf("%+v", st.Differences)
	}
	// a new commit inside the submodule moves it off the recorded id
	write(t, filepath.Join(dir, "mod", "a.txt"), "alpha\n")
	write(t, filepath.Join(dir, "mod", "c.txt"), "c")
	git(t, filepath.Join(dir, "mod"), "add", "c.txt")
	git(t, filepath.Join(dir, "mod"), "commit", "-qm", "more")
	st, err = wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || st.Clean() || st.Differences[0].Kind != gitproto.DiffGitlink {
		t.Fatalf("moved submodule: %v %+v", err, st)
	}
	// a depth bound of 1 is not exceeded by one level
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxGitlinkDepth: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeForgedConfigNeverRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh")
	}
	dir := wtRepo(t)
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "evil.sh")
	write(t, script, "#!/bin/sh\ntouch "+marker+"\ncat\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, ".gitattributes"), "* filter=x\n")
	git(t, dir, "add", ".gitattributes")
	git(t, dir, "commit", "-qm", "attrs")
	git(t, dir, "config", "core.fsmonitor", script)
	git(t, dir, "config", "filter.x.clean", script)
	git(t, dir, "config", "filter.x.smudge", script)
	git(t, dir, "config", "core.hooksPath", filepath.Dir(script))
	git(t, dir, "config", "remote.origin.url", script)
	git(t, dir, "config", "remote.origin.promisor", "true")
	git(t, dir, "config", "remote.origin.uploadpack", script)
	git(t, dir, "config", "extensions.partialClone", "origin")
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err == nil && !st.Clean() {
		t.Fatalf("%+v", st.Differences)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("configured program ran")
	}
}

func TestWorktreeForgedCommitGraph(t *testing.T) {
	dir := wtRepo(t)
	git(t, dir, "commit-graph", "write", "--reachable")
	files, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "info", "commit-graph"))
	for _, f := range files {
		_ = os.Chmod(f, 0o644)
		if err := os.WriteFile(f, []byte("CGPHforged-garbage"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("commit-graph must be ignored: %v %+v", err, st)
	}
}

func TestWorktreeForgedLooseObject(t *testing.T) {
	dir := wtRepo(t)
	sub := git(t, dir, "rev-parse", "HEAD:sub")
	tree := git(t, dir, "rev-parse", "HEAD^{tree}")
	sp := filepath.Join(dir, ".git", "objects", sub[:2], sub[2:])
	tp := filepath.Join(dir, ".git", "objects", tree[:2], tree[2:])
	b, err := os.ReadFile(sp)
	if err != nil {
		t.Skip("tree not loose")
	}
	// a valid loose tree (of "sub") under the id of the root tree
	_ = os.Remove(tp)
	if err := os.WriteFile(tp, b, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err == nil && st.Clean() {
		t.Fatal("forged object accepted")
	}
}

func TestWorktreeRefusesAlternates(t *testing.T) {
	dir := wtRepo(t)
	alt := wtRepo(t)
	write(t, filepath.Join(dir, ".git", "objects", "info", "alternates"), filepath.Join(alt, ".git", "objects")+"\n")
	_, err := func() (*gitproto.WorktreeStatus, error) {
		r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return safeCheck(t, context.Background(), r, gitproto.WorktreeOptions{})
	}()
	if err == nil {
		t.Fatal("alternates accepted")
	}
}

func TestWorktreeBounds(t *testing.T) {
	dir := wtRepo(t)
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTracked: 1}); err == nil {
		t.Error("MaxTracked not enforced")
	}
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxIndexBytes: 10}); err == nil {
		t.Error("MaxIndexBytes not enforced")
	}
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxFileBytes: 3}); err == nil {
		t.Error("MaxFileBytes not enforced")
	}
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxTreeWork: 100}); err == nil {
		t.Error("MaxTreeWork not enforced")
	}
	if _, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxWalk: 1}); err == nil {
		t.Error("MaxWalk not enforced")
	}
}

func TestWorktreeCancelled(t *testing.T) {
	dir := wtRepo(t)
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := safeCheck(t, ctx, r, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("cancelled context ignored")
	}
}

func TestWorktreeBareRefused(t *testing.T) {
	dir := wtRepo(t)
	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := safeCheck(t, context.Background(), r, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("no work tree accepted")
	}
}

// TestWorktreeNeverExecs: the reader must not be able to start a program.
func TestWorktreeNeverExecs(t *testing.T) {
	for _, f := range []string{"worktree.go", "index/index.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{`"os/exec"`, `"syscall"`, `"plugin"`, `"unsafe"`} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s imports %s", f, bad)
			}
		}
	}
}
