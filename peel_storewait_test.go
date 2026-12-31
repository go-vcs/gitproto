package gitproto

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/odb"
)

// A call that waits for the store while another one opens it stops waiting when
// its own context ends; the open goes on, and serves the call that started it.
func TestWaitForTheStoreEndsWithTheCallersContext(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git")}
	opening, release := make(chan struct{}), make(chan struct{})
	var opens atomic.Int32
	old := openStore
	openStore = func(ctx context.Context, d string, l odb.Limits) (*odb.Store, error) {
		if opens.Add(1) > 1 {
			return nil, errors.New("opened by a call that should have waited")
		}
		close(opening)
		<-release
		return odb.OpenContext(ctx, d, l)
	}
	t.Cleanup(func() { openStore = old })

	type answer struct {
		done bool
		err  error
	}
	call := func(ctx context.Context) <-chan answer {
		c := make(chan answer, 1)
		go func() {
			done, err := g.nativeRun(ctx, &storeHolder{g: g}, func(context.Context, objectStore) bool { return true })
			c <- answer{done, err}
		}()
		return c
	}
	first := call(context.Background())
	<-opening
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	select {
	case a := <-call(ctx):
		if a.done || !errors.Is(a.err, context.DeadlineExceeded) || opens.Load() != 1 {
			close(release)
			t.Fatalf("the waiting call: done=%v err=%v after %d opens, want its deadline and one open", a.done, a.err, opens.Load())
		}
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("a call with a 20 ms deadline still waits for the store after 10 s")
	}
	close(release)
	if a := <-first; !a.done || a.err != nil {
		t.Errorf("the call that opened the store: done=%v err=%v", a.done, a.err)
	}
	if err := g.Close(); err != nil {
		t.Error(err)
	}
}

// A caller without a deadline waits for the store no longer than GitTimeout;
// git then answers, and the store is neither opened nor marked by that call.
func TestWaitForTheStoreLongerThanGitTimeoutIsAnsweredByGit(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), GitTimeout: time.Nanosecond}
	opens := countOpens(t, func(context.Context, string, odb.Limits) (*odb.Store, error) {
		return nil, errors.New("opened by a call that did not have the store")
	})
	n := g.nativeStore()
	n.held <- struct{}{} // another call is in its open
	// Only the wait is too long: what follows it is not what this test times.
	ctx := lateContext{context.Background(), func() { g.GitTimeout = DefaultGitTimeout }}
	done, err := g.nativeRun(ctx, &storeHolder{g: g}, func(context.Context, objectStore) bool {
		t.Error("the read ran without the store")
		return true
	})
	if done || err != nil {
		t.Errorf("done=%v err=%v, want git to be asked", done, err)
	}
	if *opens != 0 || len(n.held) != 1 {
		t.Fatalf("%d opens, held %d: the call used a store another one has", *opens, len(n.held))
	}
	if !n.slowUntil.IsZero() || n.refused != nil {
		t.Errorf("slowUntil=%v refused=%v after a wait, want neither", n.slowUntil, n.refused)
	}
	n.unlock()
	if err := g.Close(); err != nil {
		t.Error(err)
	}
}

// An open that succeeds although its deadline has passed is kept and used: it
// is not a slow open to throw away, unclosed, and start again.
func TestLateButSuccessfulOpenIsUsed(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), GitTimeout: time.Millisecond}
	defer g.Close()
	opens := countOpens(t, func(ctx context.Context, d string, l odb.Limits) (*odb.Store, error) {
		<-ctx.Done()
		g.GitTimeout = DefaultGitTimeout // only the open is late
		return odb.OpenContext(context.Background(), d, l)
	})
	for i := range 2 {
		done, err := g.nativeRun(context.Background(), &storeHolder{g: g}, func(context.Context, objectStore) bool { return true })
		if !done || err != nil {
			t.Fatalf("call %d: done=%v err=%v, want the native answer", i, done, err)
		}
	}
	if *opens != 1 {
		t.Errorf("%d opens, want 1", *opens)
	}
}
