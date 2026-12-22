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
