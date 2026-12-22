package packwrite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// lendFake is a Source that lends what it holds, and counts the lending reads
// and the owned ones.
type lendFake struct {
	*fake
	lent, owned int
}

func (s *lendFake) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	s.owned++
	return s.fake.Read(ctx, id, max)
}

func (s *lendFake) ReadWithin(ctx context.Context, id packfile.ID, max int, w *int64) (packfile.Type, []byte, error) {
	s.owned++
	return s.fake.ReadWithin(ctx, id, max, w)
}

func (s *lendFake) ReadLent(ctx context.Context, id packfile.ID, max int, _ *int64) (packfile.Type, []byte, error) {
	s.lent++
	return s.fake.Read(ctx, id, max)
}

// lendRepo is a commit over a tree of five subtrees of six blobs each.
func lendRepo(f *fake) packfile.ID {
	var top bytes.Buffer
	for d := 0; d < 5; d++ {
		var es []ent
		for i := 0; i < 6; i++ {
			es = append(es, ent{fmt.Sprintf("f%02d", i), f.put(packfile.Blob, []byte(fmt.Sprintf("blob %d/%d", d, i)))})
		}
		sub := f.put(packfile.Tree, treeBody(es...))
		fmt.Fprintf(&top, "40000 d%d\x00", d)
		top.Write(sub[:])
	}
	tree := f.put(packfile.Tree, top.Bytes())
	return f.put(packfile.Commit, commitBody(tree, 1700000000))
}

func lendPack(t *testing.T, src Source, want packfile.ID) []byte {
	t.Helper()
	ctx := context.Background()
	p, err := NewPlan(ctx, src, Request{Want: []packfile.ID{want}, Limits: Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var buf bytes.Buffer
	if _, err := p.Write(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The planner reads through ReadLent when the Source has it, emission does
// not, and the pack is the one the planner makes from a Source without it.
func TestPlannerLendsAndTheResultIsTheSame(t *testing.T) {
	f := newFake()
	c := lendRepo(f)
	l := &lendFake{fake: f}
	withLend := lendPack(t, l, c)
	if l.lent == 0 {
		t.Fatal("the planner never used ReadLent")
	}
	without := lendPack(t, f, c)
	if !bytes.Equal(withLend, without) {
		t.Fatal("the pack written from lent reads differs from the pack written from owned reads")
	}
}

type hintFake struct {
	*fake
	n int
}

func (s *hintFake) ObjectCountHint() int { return s.n }

// A Source that knows its object count gets the plan's table sized for it once
// the plan is past presizeAt objects; never past MaxObjects, never past what
// MaxPlanBytes would let the plan hold, and the pack is the same.
func TestPlanIsPresizedFromTheObjectCount(t *testing.T) {
	defer func(v int) { presizeAt = v }(presizeAt)
	presizeAt = 8
	f := newFake()
	c := lendRepo(f)
	plan := func(src Source, lim Limits) (p *Plan) {
		t.Helper()
		lim.MinReuseRatio = -1
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("NewPlan crashed instead of planning: %v", r)
			}
		}()
		p, err := NewPlan(context.Background(), src, Request{Want: []packfile.ID{c}, Limits: lim})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		return p
	}
	if got := cap(plan(f, Limits{}).recs); got >= 5000 {
		t.Errorf("capacity %d for a source with no count", got)
	}
	if got := cap(plan(&hintFake{f, 5000}, Limits{}).recs); got != 5000 {
		t.Errorf("capacity %d, want the hint 5000", got)
	}
	if got := cap(plan(&hintFake{f, 5000}, Limits{MaxObjects: 300}).recs); got != 300 {
		t.Errorf("capacity %d, want MaxObjects 300", got)
	}
	if got := cap(plan(&hintFake{f, 5000}, Limits{MaxPlanBytes: 200 * (recBytes + seenBytes)}).recs); got >= 5000 {
		t.Errorf("capacity %d: the table outgrew MaxPlanBytes", got)
	}
	if got := cap(plan(&hintFake{f, 2}, Limits{}).recs); got >= 5000 || got < 2 {
		t.Errorf("capacity %d for a hint below the plan", got)
	}
	if got := cap(plan(&hintFake{f, 5000}, Limits{}).recs); got < 5000 {
		t.Errorf("capacity %d", got)
	}
	a, b := lendPack(t, &hintFake{f, 5000}, c), lendPack(t, f, c)
	if !bytes.Equal(a, b) {
		t.Error("a presized plan writes another pack")
	}
}

// A limit hit while the links of a tree are given is the limit's own error, as
// the budget words it: not that error wrapped again as a fault of the tree.
func TestWalkTreeReportsABudgetErrorAsItIs(t *testing.T) {
	f := newFake()
	c := lendRepo(f)
	_, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Limits: Limits{MaxObjects: 8, MinReuseRatio: -1}})
	if !errors.Is(err, packfile.ErrLimit) || !errors.Is(err, ErrRefused) {
		t.Fatalf("error %v, want a refused limit", err)
	}
	if strings.Contains(err.Error(), "tree ") {
		t.Fatalf("a budget error was worded as a fault of a tree: %v", err)
	}
}

// Everything the planner reads is lent, so none of it may be modified: the
// bytes of every object are the same after a plan as before.
func TestPlannerDoesNotWriteWhatItIsLent(t *testing.T) {
	f := newFake()
	c := lendRepo(f)
	before := map[packfile.ID]uint32{}
	for id, o := range f.objs {
		before[id] = crc32.ChecksumIEEE(o.data)
	}
	l := &lendFake{fake: f}
	lendPack(t, l, c)
	if l.lent == 0 {
		t.Fatal("nothing was lent")
	}
	for id, o := range f.objs {
		if crc32.ChecksumIEEE(o.data) != before[id] {
			t.Fatalf("object %s was written by the planner", id)
		}
	}
}
