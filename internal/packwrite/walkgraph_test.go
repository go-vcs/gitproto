package packwrite

import (
	"context"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// graphed is a small history, W (wants) on P and H (the client's) on P, with
// a CommitInfo answering from what the commits hold, to be bent by a test.
//
//	W: tree {x, y}, parent P     H: tree {x}, parent P     P: tree {x}
type graphed struct {
	f       *fake
	x, y    packfile.ID
	tw, tp  packfile.ID
	w, h, p packfile.ID
	info    map[packfile.ID]gi
	src     Source
}

type gi struct {
	tree    packfile.ID
	parents []packfile.ID
	when    int64
}

func newGraphed() *graphed {
	f := newFake()
	g := &graphed{f: f, info: map[packfile.ID]gi{}}
	g.x = f.put(packfile.Blob, []byte("x\n"))
	g.y = f.put(packfile.Blob, []byte("y\n"))
	g.tp = f.put(packfile.Tree, treeBody(ent{"x", g.x}))
	g.tw = f.put(packfile.Tree, treeBody(ent{"x", g.x}, ent{"y", g.y}))
	g.p = f.put(packfile.Commit, commitBody(g.tp, 800))
	g.h = f.put(packfile.Commit, commitBody(g.tp, 900, g.p))
	g.w = f.put(packfile.Commit, commitBody(g.tw, 1000, g.p))
	g.info[g.p] = gi{g.tp, nil, 800}
	g.info[g.h] = gi{g.tp, []packfile.ID{g.p}, 900}
	g.info[g.w] = gi{g.tw, []packfile.ID{g.p}, 1000}
	return g
}

func (g *graphed) request() Request {
	return Request{
		Want: []packfile.ID{g.w}, Have: []packfile.ID{g.h}, Limits: noLimit(),
		CommitInfo: func(id packfile.ID) (packfile.ID, []packfile.ID, int64, bool) {
			i, ok := g.info[id]
			return i.tree, i.parents, i.when, ok
		},
	}
}

func (g *graphed) plan(t *testing.T, req Request) (*Plan, error) {
	t.Helper()
	var p *Plan
	var err error
	noPanic(t, "NewPlan", func() { p, err = NewPlan(context.Background(), g.source(), req) })
	return p, err
}

func (g *graphed) source() Source {
	if g.src != nil {
		return g.src
	}
	return g.f
}

// unreadable is a store that says a commit is there and then cannot read it,
// as a pack that went bad between the two would.
type unreadable struct {
	*fake
	id packfile.ID
}

func (u *unreadable) Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	if id == u.id {
		return packfile.Commit, true, nil
	}
	return u.fake.Type(ctx, id)
}

func (u *unreadable) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	return u.fake.Read(ctx, id, max)
}

func (u *unreadable) ReadWithin(ctx context.Context, id packfile.ID, max int, c *int64) (packfile.Type, []byte, error) {
	return u.fake.ReadWithin(ctx, id, max, c)
}

// TestHonestGraphIsUsed is the control of the tests below: a graph that agrees
// with the commits gives the plan the commits give.
func TestHonestGraphIsUsed(t *testing.T) {
	g := newGraphed()
	p, err := g.plan(t, g.request())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !inPlan(p, g.y) || inPlan(p, g.x) {
		t.Errorf("y in plan %v, x in plan %v: want y sent and x held", inPlan(p, g.y), inPlan(p, g.x))
	}
}

// TestGraphForgedBoundaryIsRead: the graph gives P, the parent of both the
// wanted and the client's commit, a tree that holds y. Taken as the client's,
// that tree would leave y out of the pack, which then does not hold what the
// wanted commit needs. P is read, the disagreement found, the plan made again
// without the graph.
func TestGraphForgedBoundaryIsRead(t *testing.T) {
	g := newGraphed()
	g.info[g.p] = gi{g.tw, nil, 800}
	p, err := g.plan(t, g.request())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !inPlan(p, g.y) {
		t.Errorf("y is not in the plan: a forged boundary commit left it out")
	}
	if inPlan(p, g.x) {
		t.Errorf("x is in the plan: the client holds it through P")
	}
}

// TestGraphForgedWantIsRead: the graph gives the wanted commit another tree.
// The commit is read, the plan made again without the graph.
func TestGraphForgedWantIsRead(t *testing.T) {
	g := newGraphed()
	g.info[g.w] = gi{g.tp, []packfile.ID{g.p}, 1000}
	p, err := g.plan(t, g.request())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !inPlan(p, g.y) || !inPlan(p, g.tw) {
		t.Errorf("the tree of W and y are not both in the plan: a forged want was taken")
	}
}

// TestGraphAnswersForAMissingCommit: the graph holds a commit the store does
// not. As a have it is skipped like any have that cannot be read; as a want
// the plan is refused.
func TestGraphAnswersForAMissingCommit(t *testing.T) {
	g := newGraphed()
	ghost := mustID(t, "1111111111111111111111111111111111111111")
	g.info[ghost] = gi{g.tp, nil, 700}
	g.src = &unreadable{fake: g.f, id: ghost}

	req := g.request()
	req.Have = []packfile.ID{ghost, g.h}
	p, err := g.plan(t, req)
	if err != nil {
		t.Fatalf("a have that cannot be read refused the plan: %v", err)
	}
	if !inPlan(p, g.y) || inPlan(p, g.x) {
		t.Errorf("the plan differs with a have that cannot be read")
	}
	p.Close()

	req = g.request()
	req.Want = []packfile.ID{ghost}
	p, err = g.plan(t, req)
	if err == nil {
		p.Close()
		t.Errorf("a want that cannot be read was planned")
	}
}
