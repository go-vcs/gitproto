package packwrite

import (
	"context"
	"errors"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// diamondOverClient is W over A and B, both over X, which a have H (older than
// A and B, newer than X) also has as parent; under X lie depth more commits
// of the client's. X is queued by A and by B while it is still interesting,
// then found to be the client's by H.
func diamondOverClient(depth int) (*fake, packfile.ID, packfile.ID) {
	f := newFake()
	tree := f.put(packfile.Tree, treeBody(ent{"f", f.put(packfile.Blob, []byte("x"))}))
	var below []packfile.ID
	for i := 0; i < depth; i++ {
		below = []packfile.ID{f.put(packfile.Commit, commitBody(tree, 1000+i, below...))}
	}
	x := f.put(packfile.Commit, commitBody(tree, 5000, below...))
	a := f.put(packfile.Commit, commitBody(tree, 9000, x))
	b := f.put(packfile.Commit, commitBody(tree, 8000, x))
	h := f.put(packfile.Commit, commitBody(tree, 6000, x))
	w := f.put(packfile.Commit, commitBody(tree, 10000, a, b))
	return f, w, h
}

// A commit queued twice would be counted twice as interesting and once only
// when found to be the client's: the walk would then never see the queue as
// the client's alone and go down the whole of the client's history.
func TestWalkStopsAboveTheClientsHistory(t *testing.T) {
	reads := map[int]int{}
	for _, depth := range []int{20, 200} {
		f, w, h := diamondOverClient(depth)
		p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{w}, Have: []packfile.ID{h}, Limits: Limits{MinReuseRatio: -1}})
		if err != nil {
			t.Fatal(err)
		}
		if st := p.Stats(); st.Commits != 3 {
			t.Errorf("depth %d: %d commits sent, want 3", depth, st.Commits)
		}
		p.Close()
		reads[depth] = f.reads
	}
	if reads[20] != reads[200] {
		t.Errorf("reads %v: the walk went down the client's history", reads)
	}
}

// Marking the client's commits is charged, and its refusal is not dropped
// even when nothing is charged after it.
func TestClientCommitsAreCharged(t *testing.T) {
	f := newFake()
	tree := f.put(packfile.Tree, treeBody(ent{"f", f.put(packfile.Blob, []byte("x"))}))
	c := f.put(packfile.Commit, commitBody(tree, 1700000000))
	// reading the commit, then marking it as the client's
	const need = 160 + seenBytes
	for _, tc := range []struct {
		max int64
		ok  bool
	}{{need, true}, {need - 1, false}} {
		p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Have: []packfile.ID{c},
			Limits: Limits{MaxPlanBytes: tc.max, MinReuseRatio: -1}})
		if tc.ok {
			if err != nil || p.Len() != 0 {
				t.Fatalf("MaxPlanBytes %d: %v", tc.max, err)
			}
			p.Close()
		} else if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("MaxPlanBytes %d: got %v, want a refusal for a limit", tc.max, err)
		}
	}
}
