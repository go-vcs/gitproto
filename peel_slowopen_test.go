package gitproto

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/odb"
)

// countOpens replaces openStore with open for one test and counts its calls.
func countOpens(t *testing.T, open func(context.Context, string, odb.Limits) (*odb.Store, error)) *int {
	t.Helper()
	n := new(int)
	old := openStore
	openStore = func(ctx context.Context, dir string, lim odb.Limits) (*odb.Store, error) {
		*n++
		return open(ctx, dir, lim)
	}
	t.Cleanup(func() { openStore = old })
	return n
}

// An open that blocks past GitTimeout leaves the call to git, and the calls
// after it go to git without starting the open again, until slowOpenTTL.
func TestOpenSlowerThanGitTimeoutIsAnsweredByGit(t *testing.T) {
	dir, commit, _ := realRepo(t)
	clock := time.Now()
	oldNow := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = oldNow })
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), GitTimeout: time.Millisecond}
	defer g.Close()
	opens := countOpens(t, func(ctx context.Context, _ string, _ odb.Limits) (*odb.Store, error) {
		<-ctx.Done()
		// The open has met its deadline; the git process that answers next is not
		// what this test times.
		g.GitTimeout = DefaultGitTimeout
		return nil, ctx.Err()
	})
	call := func(name string, wantOpens int) {
		t.Helper()
		got, err := g.CommonCommits(context.Background(), []string{commit})
		if err != nil || len(got) != 1 || got[0] != commit {
			t.Fatalf("%s: %v %v, want git's answer", name, got, err)
		}
		if *opens != wantOpens {
			t.Fatalf("%s: %d opens, want %d", name, *opens, wantOpens)
		}
	}
	call("first call", 1)
	call("second call", 1)
	clock = clock.Add(slowOpenTTL - 1)
	call("just under the ttl", 1)
	g.GitTimeout = time.Millisecond
	clock = clock.Add(1)
	call("at the ttl", 2)
}

// lateContext is slow to tell its deadline, which it does not have. WithTimeout
// asks for it after it has read the clock, so a shorter timeout on a lateContext
// is over before the call it bounds starts, whatever the machine's timers do.
// asked runs each time, so that a test can give the calls after it more time.
type lateContext struct {
	context.Context
	asked func()
}

func (c lateContext) Deadline() (time.Time, bool) {
	time.Sleep(time.Millisecond)
	c.asked()
	return time.Time{}, false
}

// The store of an open Repository is under the same rule as the one opened by
// path.
func TestSlowOpenThroughARepositoryIsAnsweredByGit(t *testing.T) {
	dir, commit, _ := realRepo(t)
	g := NewGitRepo(openRepo(t, filepath.Join(dir, ".git")))
	defer g.Close()
	g.GitTimeout = time.Nanosecond
	// Only the open is too slow: what follows it is not what this test times.
	ctx := lateContext{context.Background(), func() { g.GitTimeout = DefaultGitTimeout }}
	done, err := g.nativeRun(ctx, &storeHolder{g: g, r: g.Repo}, func(context.Context, objectStore) bool {
		t.Error("the read ran after an open that was too slow")
		return true
	})
	if done || err != nil {
		t.Fatalf("done=%v err=%v, want git to be asked", done, err)
	}
	if n := g.nativeStore(); n.slowUntil.IsZero() || n.refused != nil {
		t.Errorf("slowUntil=%v refused=%v, want a slow open and no refusal", n.slowUntil, n.refused)
	}
	if got, err := g.CommonCommits(context.Background(), []string{commit}); err != nil || len(got) != 1 || got[0] != commit {
		t.Errorf("the next call: %v %v, want git's answer", got, err)
	}
	if g.nativeStore().s != nil {
		t.Error("the store was opened again before slowOpenTTL")
	}
}

// The caller's own cancellation during the open is the error of the call, and
// says nothing about the store: the next call opens it.
func TestCancelledOpenIsNotASlowOne(t *testing.T) {
	dir, commit, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), Git: filepath.Join(t.TempDir(), "no-such-git")}
	defer g.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opens := countOpens(t, func(c context.Context, d string, l odb.Limits) (*odb.Store, error) {
		if ctx.Err() == nil {
			cancel()
			<-c.Done()
			return nil, c.Err()
		}
		return odb.OpenContext(c, d, l)
	})
	if got, err := g.CommonCommits(ctx, []string{commit}); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancelled during the open: %v %v", got, err)
	}
	if got, err := g.CommonCommits(context.Background(), []string{commit}); err != nil || len(got) != 1 {
		t.Fatalf("the next call: %v %v", got, err)
	}
	if *opens != 2 {
		t.Errorf("%d opens, want 2", *opens)
	}
}

// The time an open took is not taken from the read that follows it.
func TestReadHasItsOwnBoundAfterTheOpen(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git")}
	defer g.Close()
	const openTook = 50 * time.Millisecond
	var openBy time.Time
	countOpens(t, func(c context.Context, d string, l odb.Limits) (*odb.Store, error) {
		openBy, _ = c.Deadline()
		time.Sleep(openTook)
		return odb.OpenContext(c, d, l)
	})
	var readBy time.Time
	done, err := g.nativeRun(context.Background(), &storeHolder{g: g}, func(c context.Context, _ objectStore) bool {
		readBy, _ = c.Deadline()
		return true
	})
	if !done || err != nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if openBy.IsZero() || readBy.Sub(openBy) < openTook/2 {
		t.Errorf("the open ends by %v, the read by %v: one bound for both", openBy, readBy)
	}
}
