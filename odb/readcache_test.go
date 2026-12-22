package odb

import (
	"bytes"
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

// repackedRepo is a repository whose history is stored as real deltas.
func repackedRepo(t *testing.T, commits int) (string, []refObj) {
	t.Helper()
	repo := newRepo(t, commits)
	git(t, repo, "repack", "-adf")
	git(t, repo, "prune-packed")
	return repo, allObjects(t, repo)
}

// The read cache changes how bytes are fetched, never which: every object reads
// the same with and without it, the first time and from the cache.
func TestReadCacheAnswersLikeTheUncachedStore(t *testing.T) {
	repo, objs := repackedRepo(t, 30)
	s := mustOpen(t, objDir(repo), Limits{ReadCache: true})
	for round := 0; round < 3; round++ {
		compareAll(t, s, objs)
	}
	if s.dcache == nil || s.dcache.ll.Len() == 0 {
		t.Fatal("the delta cache kept nothing: the test does not exercise it")
	}
	// A cold store read in the reverse order starts each chain from its middle.
	s2 := mustOpen(t, objDir(repo), Limits{ReadCache: true})
	for i := len(objs) - 1; i >= 0; i-- {
		compareAll(t, s2, objs[i:i+1])
	}
}

// What a caller is given is its own: changing it must not change what the next
// read of the object (or of one built on it) returns.
func TestReadCacheHandsOutCopies(t *testing.T) {
	repo, objs := repackedRepo(t, 20)
	s := mustOpen(t, objDir(repo), Limits{ReadCache: true})
	ctx := context.Background()
	for _, o := range objs {
		_, data, err := s.Read(ctx, o.id, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		for i := range data {
			data[i] ^= 0xff
		}
	}
	compareAll(t, s, objs)
}

// Reads from many goroutines share the block cache and the delta cache.
func TestReadCacheConcurrent(t *testing.T) {
	repo, objs := repackedRepo(t, 20)
	s := mustOpen(t, objDir(repo), Limits{ReadCache: true})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			ctx := context.Background()
			for i := range objs {
				o := objs[(i*7+g)%len(objs)]
				ty, data, err := s.Read(ctx, o.id, 1<<30)
				if err != nil || ty != o.typ || !bytes.Equal(data, o.data) {
					t.Errorf("goroutine %d: Read(%s) = %v %d bytes %v", g, o.id, ty, len(data), err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// An object larger than the caller's limit is refused whether or not the cache
// holds it.
func TestReadCacheHonoursTheCallersLimit(t *testing.T) {
	repo, objs := repackedRepo(t, 12)
	s := mustOpen(t, objDir(repo), Limits{ReadCache: true})
	compareAll(t, s, objs)
	ctx := context.Background()
	for _, o := range objs {
		if len(o.data) < 2 {
			continue
		}
		if _, _, err := s.Read(ctx, o.id, len(o.data)-1); err == nil {
			t.Fatalf("Read(%s, max %d) of %d bytes answered", o.id, len(o.data)-1, len(o.data))
		}
	}
}

// A call that opted in with WithPackRecheck trusts a recent look at its pack
// files; every other call still looks each time and sees a pack that is gone.
func TestPackRecheckIsOptIn(t *testing.T) {
	pruneSkip(t)
	repo, objs := repackedRepo(t, 6)
	s := mustOpen(t, objDir(repo), Limits{})
	ctx := context.Background()
	trusting := WithPackRecheck(ctx, time.Hour)
	for _, o := range objs {
		if _, _, err := s.Read(trusting, o.id, 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	pack, idx := onlyPackOf(t, repo)
	must(t, os.Remove(pack))
	must(t, os.Remove(idx))
	o := objs[0]
	if _, _, err := s.Read(trusting, o.id, 1<<30); err != nil {
		t.Fatalf("a call that trusts a recent look missed: %v", err)
	}
	if _, ok, err := s.Type(ctx, o.id); err != nil || ok {
		t.Fatalf("Type = %v, %v after the pack was removed; want a miss from a call that did not opt in", ok, err)
	}
}
