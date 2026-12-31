package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// bigRepo makes a repository whose single pack has n blobs besides one commit,
// so that its pack index is large: the cost the shared store must pay once, not
// once per call.
func bigRepo(t *testing.T, n int) (gitDir, commit string) {
	t.Helper()
	dir := t.TempDir()
	git := func(stdin []byte, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		cmd.Stdin = bytes.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(nil, "init", "-q")
	var in bytes.Buffer
	for i := range n {
		fmt.Fprintf(&in, "blob\nmark :%d\ndata %d\n%d\n", i+1, len(fmt.Sprint(i)), i)
	}
	in.WriteString("commit refs/heads/main\ncommitter t <t@example.org> 1 +0000\ndata 1\nx\n")
	for i := range n {
		fmt.Fprintf(&in, "M 100644 :%d f%d\n", i+1, i)
	}
	git(in.Bytes(), "fast-import", "--quiet")
	git(nil, "repack", "-a", "-d", "-q")
	return filepath.Join(dir, ".git"), git(nil, "rev-parse", "refs/heads/main")
}

// allocated is the bytes the heap gave out while f ran (exact, unlike a time).
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// The pack index is read into the heap once per GitRepo, not once per call:
// the first CommonCommits pays for the idx, the next ones must not (they cost
// 11 MB each on a 400 000-object pack before the store was shared).
func TestCommonCommitsReloadsNoIdx(t *testing.T) {
	dir, commit := bigRepo(t, 30000)
	g := &GitRepo{Dir: dir, Git: filepath.Join(t.TempDir(), "no-such-git")}
	defer g.Close()
	ctx := context.Background()
	call := func() {
		got, err := g.CommonCommits(ctx, []string{commit})
		if err != nil || len(got) != 1 || got[0] != commit {
			t.Fatalf("CommonCommits: %v %v", got, err)
		}
	}
	first := allocated(call)
	second := allocated(call)
	const idxFloor = 600 << 10 // 30 000 entries of 28+ bytes
	if first < idxFloor {
		t.Fatalf("the first call allocated %d B: the control does not see an idx load", first)
	}
	if second > 64<<10 {
		t.Errorf("the second call allocated %d B (first %d): the idx was reloaded", second, first)
	}
	t.Logf("first call %d B, second call %d B", first, second)
}

// A pack a push adds after the store opened is found on the next lookup that
// misses (git's reprepare_packed_git), without reopening the store.
func TestSharedStoreSeesAPackAddedLater(t *testing.T) {
	dir, commit := realRepoGitDir(t)
	g := &GitRepo{Dir: dir, Git: filepath.Join(t.TempDir(), "no-such-git")}
	defer g.Close()
	ctx := context.Background()
	if got, err := g.CommonCommits(ctx, []string{commit}); err != nil || len(got) != 1 {
		t.Fatalf("first: %v %v", got, err)
	}
	// A second commit, packed away (its loose object goes), after the store opened.
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", filepath.Dir(dir), "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("commit", "-q", "--allow-empty", "-m", "second")
	second := run("rev-parse", "HEAD")
	run("repack", "-a", "-d", "-q")
	if got, err := g.CommonCommits(ctx, []string{second, commit}); err != nil || len(got) != 2 {
		t.Fatalf("after the push: %v %v", got, err)
	}
}

func realRepoGitDir(t *testing.T) (gitDir, commit string) {
	t.Helper()
	d, c, _ := realRepo(t)
	return filepath.Join(d, ".git"), c
}

// One GitRepo serves many goroutines through the one store (run under -race).
func TestSharedStoreIsSafeForConcurrentCalls(t *testing.T) {
	dir, commit, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), Git: filepath.Join(t.TempDir(), "no-such-git")}
	defer g.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				got, err := g.CommonCommits(context.Background(), []string{commit, commit})
				if err != nil || len(got) != 2 {
					errs <- fmt.Errorf("CommonCommits: %v %v", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// After Close the native store is gone and never reopened: git answers.
func TestCloseReleasesTheStoreAndGitAnswers(t *testing.T) {
	dir, commit, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git")}
	ctx := context.Background()
	if _, err := g.CommonCommits(ctx, []string{commit}); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if g.nativeStore().s != nil {
		t.Error("the store is still held after Close")
	}
	got, err := g.CommonCommits(ctx, []string{commit})
	if err != nil || len(got) != 1 {
		t.Fatalf("after Close: %v %v", got, err)
	}
	if g.nativeStore().s != nil {
		t.Error("a closed GitRepo reopened the store")
	}
}

// openThenBound opens the shared store without a bound, then sets GitTimeout to
// d, so that what d stops is the read and never the open.
func openThenBound(t *testing.T, g *GitRepo, d time.Duration) {
	t.Helper()
	g.GitTimeout = -1
	if (&storeHolder{g: g}).get(context.Background()) == nil {
		t.Fatal("the store did not open")
	}
	g.GitTimeout = d
}

// GitTimeout bounds the native read too: a native read still running when the
// deadline passes ends with the deadline as the error of the call, not a silent
// fallback to a git process. The read blocks on its context, so the test does
// not depend on the clock's resolution (a read that finishes before the
// deadline is an answer, and on a coarse clock a tiny timeout may not have
// expired by then).
func TestGitTimeoutBoundsTheNativeRead(t *testing.T) {
	dir, commit, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), Git: filepath.Join(t.TempDir(), "no-such-git")}
	defer g.Close()
	openThenBound(t, g, time.Millisecond)
	done, err := g.nativeRun(context.Background(), &storeHolder{g: g}, func(c context.Context, _ objectStore) bool {
		<-c.Done()
		return false
	})
	if done || err != context.DeadlineExceeded {
		t.Fatalf("a native read blocked past GitTimeout: done=%v err=%v", done, err)
	}
	g.GitTimeout = -1
	if got, err := g.CommonCommits(context.Background(), []string{commit}); err != nil || len(got) != 1 {
		t.Fatalf("a negative GitTimeout is no bound: %v %v", got, err)
	}
}

// The deadline of a native peel is the call's error too: git is not asked. The
// store is a seam that blocks on its context, so no clock resolution is needed.
func TestGitTimeoutBoundsTheNativePeel(t *testing.T) {
	dir, commit, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), Git: filepath.Join(t.TempDir(), "no-such-git")}
	defer g.Close()
	openThenBound(t, g, time.Millisecond)
	prev := peelStore
	peelStore = func(c context.Context, _ objectStore, _ []string) ([]string, error) {
		<-c.Done()
		return nil, c.Err()
	}
	lines, err := g.peelBatch(context.Background(), &storeHolder{g: g}, []string{commit})
	peelStore = prev
	// The deadline itself, not a git error that wraps one: git was not asked.
	if err != context.DeadlineExceeded || lines != nil {
		t.Fatalf("peelBatch under a 1 ns GitTimeout: %v %v", lines, err)
	}
	g.GitTimeout = -1
	lines, err = g.peelBatch(context.Background(), &storeHolder{g: g}, []string{commit})
	if err != nil || len(lines) != 1 || lines[0] != commit {
		t.Fatalf("without a bound: %v %v", lines, err)
	}
}

// The tags git refuses to parse (parse_tag_buffer: no "tag " header, or under 64
// bytes) are refused here too, so git is asked and fails.
func TestTagTargetMatchesGitsMinimumShape(t *testing.T) {
	good := oidN(1)
	for name, data := range map[string]string{
		"no tag header":      "object " + good + "\ntype commit\n",
		"60 bytes":           ("object " + good + "\ntype commit\ntag t\n")[:60],
		"unterminated tag":   "object " + good + "\ntype commit\ntag v1.0.0 and more padding here",
		"tag then no EOL":    "object " + good + "\ntype commit\ntag ",
		"header out of line": "object " + good + "\ntype commit\nx tag t\n\nmessage padding",
	} {
		if id, typ, err := tagTarget([]byte(data)); !errors.Is(err, errNativeRefused) {
			t.Errorf("%s: %q %v %v", name, id, typ, err)
		}
	}
	if _, _, err := tagTarget([]byte(tagOf(good, "commit"))); err != nil {
		t.Errorf("a well-formed tag: %v", err)
	}
}

// Each line of a header git requires is required here, with the buffer long
// enough (64 bytes or more) that the size floor is not what refuses it; and the
// floor itself is exactly hexsz + 24: 63 bytes refused, 64 accepted.
func TestTagTargetRefusesEachMalformedHeader(t *testing.T) {
	good := oidN(1)
	pad := "xxxxxxxxxxxxxxxxxxxx"
	for name, data := range map[string]string{
		"63 bytes":           "object " + good + "\ntype tag\ntag x\n",
		"id not newline":     "object " + good + "Xtype commit\ntag t\n" + pad,
		"id not hex":         "object " + strings.Repeat("z", 40) + "\ntype commit\ntag t\n" + pad,
		"no type keyword":    "object " + good + "\ncommit\ntag t\n" + pad,
		"no object keyword":  "objekt " + good + "\ntype commit\ntag t\n" + pad,
		"unterminated type":  "object " + good + "\ntype commit" + pad + pad,
		"no tag keyword":     "object " + good + "\ntype commit\nt x\n" + pad,
		"type then no lines": "object " + good + "\ntype commit\n" + pad + pad,
	} {
		if id, typ, err := tagTarget([]byte(data)); !errors.Is(err, errNativeRefused) {
			t.Errorf("%s: %q %v %v", name, id, typ, err)
		}
	}
	id, typ, err := tagTarget([]byte("object " + good + "\ntype blob\ntag x\n"))
	if err != nil || id.String() != good || typ != packfile.Blob {
		t.Errorf("the 64-byte tag: %v %v %v", id, typ, err)
	}
}

// A holder asks once: a refusal stands for the rest of the call, even if the
// repository would answer now.
func TestStoreHolderAsksOnce(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), NoNativeObjects: true}
	defer g.Close()
	h := &storeHolder{g: g}
	if h.get(context.Background()) != nil {
		t.Fatal("NoNativeObjects still gave a store")
	}
	g.NoNativeObjects = false
	if h.get(context.Background()) != nil {
		t.Error("the holder asked a second time")
	}
	if (&storeHolder{g: g}).get(context.Background()) == nil {
		t.Error("a fresh holder of the same repository has no store")
	}
}

// With no store, nativeRun says git must answer and does not call f.
func TestNativeRunWithoutStoreLeavesItToGit(t *testing.T) {
	g := &GitRepo{Dir: t.TempDir(), NoNativeObjects: true}
	called := false
	done, err := g.nativeRun(context.Background(), &storeHolder{g: g}, func(context.Context, objectStore) bool {
		called = true
		return true
	})
	if done || err != nil || called {
		t.Errorf("done=%v err=%v called=%v", done, err, called)
	}
}

// Close of a GitRepo that never opened a store is a no-op that still shuts it.
func TestCloseBeforeAnyStore(t *testing.T) {
	g := &GitRepo{Dir: t.TempDir()}
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := g.nativeStore(); !n.closed || n.s != nil {
		t.Errorf("closed=%v s=%v", n.closed, n.s)
	}
}

// A store that comes with an error is not used, and not kept.
func TestOpenErrorHoldsNoStore(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git")}
	defer g.Close()
	old := openStore
	defer func() { openStore = old }()
	var leaked *odb.Store
	openStore = func(ctx context.Context, d string, l odb.Limits) (*odb.Store, error) {
		s, err := odb.OpenContext(ctx, d, l)
		leaked = s
		if err != nil {
			return nil, err
		}
		return s, errors.New("refused after opening")
	}
	h := &storeHolder{g: g}
	if h.get(context.Background()) != nil {
		t.Error("a store returned with an error was used")
	}
	if g.nativeStore().s != nil {
		t.Error("a store returned with an error was kept")
	}
	if leaked != nil {
		leaked.Close()
	}
}
