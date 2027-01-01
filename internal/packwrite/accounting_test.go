package packwrite

// The plan's bookkeeping: which packs it holds, what it closes, how it resolves
// stored deltas. This file sorts first on purpose: its tests turn a panic into
// a failed assertion, and they must run before a test that would let the same
// fault crash the binary.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// noPanic runs f and fails the test, with an assertion and not a crash, if it
// panics.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked: %v", what, r)
		}
	}()
	f()
}

// newPlan is NewPlan, a panic being a failure.
func newPlan(t *testing.T, src Source, req Request) *Plan {
	t.Helper()
	var p *Plan
	var err error
	noPanic(t, "NewPlan", func() { p, err = NewPlan(context.Background(), src, req) })
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func recOf(t *testing.T, p *Plan, id packfile.ID) (int, *rec) {
	t.Helper()
	for i := range p.recs {
		if p.recs[i].id == id {
			return i, &p.recs[i]
		}
	}
	t.Fatalf("object %s is not in the plan", id)
	return 0, nil
}

func inPlan(p *Plan, id packfile.ID) bool {
	for i := range p.recs {
		if p.recs[i].id == id {
			return true
		}
	}
	return false
}

// twoPacks is a fake whose two blobs are stored whole in two packs, and the
// commit that holds them.
func twoPacks() (*fake, packfile.ID, packfile.ID) {
	f := newFake()
	x, y := blobID(1), blobID(2)
	f.full(x, 100)
	f.full(y, 100)
	f.objs[y].entry.Pack = "pack-other"
	return f, x, y
}

func TestPlanHoldsOneAnchorPerPack(t *testing.T) {
	f, x, y := twoPacks()
	p := newPlan(t, f, Request{Want: []packfile.ID{x, y}, Limits: noLimit()})
	defer p.Close()
	if len(p.anchors) != 2 {
		t.Fatalf("%d anchors for two packs, want 2", len(p.anchors))
	}
	if p.anchors[0].Pack == p.anchors[1].Pack {
		t.Fatalf("both anchors are of %s", p.anchors[0].Pack)
	}
	for _, id := range []packfile.ID{x, y} {
		if _, r := recOf(t, p, id); r.mode != modeFull || r.base != -1 || r.depth != 0 {
			t.Errorf("%s: mode %d base %d depth %d, want reused whole", id, r.mode, r.base, r.depth)
		}
	}
}

func TestPlanCloseTwice(t *testing.T) {
	f, x, y := twoPacks()
	p := newPlan(t, f, Request{Want: []packfile.ID{x, y}, Limits: noLimit()})
	noPanic(t, "Close", func() {
		if err := p.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
	})
	noPanic(t, "a second Close", func() {
		if err := p.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})
	for i, e := range p.anchors {
		if e != nil {
			t.Errorf("anchor %d is still held after Close", i)
		}
	}
}

func TestPlanCloseReportsTheFirstError(t *testing.T) {
	f, x, y := twoPacks()
	p := newPlan(t, f, Request{Want: []packfile.ID{x, y}, Limits: noLimit()})
	if len(p.anchors) != 2 {
		p.Close()
		t.Fatalf("%d anchors, want 2", len(p.anchors))
	}
	firstPack := p.anchors[0].Pack
	saved := closeEntry
	t.Cleanup(func() { closeEntry = saved })
	var closed []string
	closeEntry = func(e *odb.Entry) error {
		closed = append(closed, e.Pack)
		return fmt.Errorf("closing %s failed", e.Pack)
	}
	err := p.Close()
	if err == nil {
		t.Fatal("Close returned nil when closing every pack failed")
	}
	if want := "closing " + firstPack + " failed"; err.Error() != want {
		t.Errorf("Close returned %q, want the first error %q", err, want)
	}
	if len(closed) != 2 {
		t.Errorf("Close closed %v, want both packs even after an error", closed)
	}
}

// thinChain is a fake where the client has A (in the have's tree) and the
// want's tree holds B, stored as a delta over A, then C, stored as a delta over
// B.
func thinChain() (f *fake, want, have, a, b, c packfile.ID) {
	f = newFake()
	a, b, c = blobID(0), blobID(1), blobID(2)
	f.full(a, 100)
	f.delta(b, a, 200)
	f.delta(c, b, 300)
	th := f.put(packfile.Tree, treeBody(ent{"a", a}))
	have = f.put(packfile.Commit, commitBody(th, 1700000000))
	tw := f.put(packfile.Tree, treeBody(ent{"b", b}, ent{"c", c}))
	want = f.put(packfile.Commit, commitBody(tw, 1700000100, have))
	return f, want, have, a, b, c
}

// TestResolveThinAndKept: B's base is the client's, so B stays a delta in a
// thin pack (depth 1); C's base is B, in the pack, which makes it depth 2.
func TestResolveThinAndKept(t *testing.T) {
	f, want, have, a, b, c := thinChain()
	lim := noLimit()
	lim.MaxDeltaDepth = 5
	p := newPlan(t, f, Request{Want: []packfile.ID{want}, Have: []packfile.ID{have}, Thin: true, Limits: lim})
	defer p.Close()
	if inPlan(p, a) {
		t.Errorf("A, which the client has, is in the plan")
	}
	ib, rb := recOf(t, p, b)
	_, rc := recOf(t, p, c)
	if rb.mode != modeThin || rb.base != -1 || rb.depth != 1 {
		t.Errorf("B: mode %d base %d depth %d, want thin over the client's A at depth 1", rb.mode, rb.base, rb.depth)
	}
	if rc.mode != modeDelta || rc.base != int32(ib) || rc.depth != 2 {
		t.Errorf("C: mode %d base %d depth %d, want a delta over B (%d) at depth 2", rc.mode, rc.base, rc.depth, ib)
	}
	if len(p.anchors) != 1 {
		t.Errorf("%d anchors for one pack, want 1", len(p.anchors))
	}
	if got := p.thinBase[int32(ib)]; got != a {
		t.Errorf("the thin base of B is %s, want A %s", got, a)
	}
}

// TestResolveNotThin: the same objects without Thin. B's base is not in the
// pack, so B is written whole; C stays a delta over it.
func TestResolveNotThin(t *testing.T) {
	f, want, have, _, b, c := thinChain()
	p := newPlan(t, f, Request{Want: []packfile.ID{want}, Have: []packfile.ID{have}, Limits: noLimit()})
	defer p.Close()
	ib, rb := recOf(t, p, b)
	_, rc := recOf(t, p, c)
	if rb.mode != modeMat || rb.base != -1 || rb.depth != 0 {
		t.Errorf("B: mode %d base %d depth %d, want written whole", rb.mode, rb.base, rb.depth)
	}
	if rc.mode != modeDelta || rc.base != int32(ib) || rc.depth != 1 {
		t.Errorf("C: mode %d base %d depth %d, want a delta over B (%d) at depth 1", rc.mode, rc.base, rc.depth, ib)
	}
	if _, ok := p.thinBase[int32(ib)]; ok {
		t.Errorf("B, written whole, still has a thin base")
	}
}

// TestResolveDepthOfADoneBase: B is resolved first (thin, depth 1); C, met
// next, finds B done and must count from B's depth, which puts it past
// MaxDeltaDepth 1.
func TestResolveDepthOfADoneBase(t *testing.T) {
	f, want, have, _, b, c := thinChain()
	lim := noLimit()
	lim.MaxDeltaDepth = 1
	p := newPlan(t, f, Request{Want: []packfile.ID{want}, Have: []packfile.ID{have}, Thin: true, Limits: lim})
	defer p.Close()
	ib, rb := recOf(t, p, b)
	ic, rc := recOf(t, p, c)
	if ib > ic {
		t.Fatalf("B is record %d, after C (%d): the test needs B resolved first", ib, ic)
	}
	if rb.mode != modeThin || rb.depth != 1 {
		t.Errorf("B: mode %d depth %d, want thin at depth 1", rb.mode, rb.depth)
	}
	if rc.mode != modeMat || rc.depth != 0 {
		t.Errorf("C: mode %d depth %d, want written whole (depth 2 > MaxDeltaDepth 1)", rc.mode, rc.depth)
	}
}

// recorder is a store that keeps every entry it hands out.
type recorder struct {
	*odb.Store
	got []*odb.Entry
}

func (r *recorder) keep(e *odb.Entry, err error) (*odb.Entry, error) {
	if e != nil {
		r.got = append(r.got, e)
	}
	return e, err
}

func (r *recorder) Locate(ctx context.Context, id packfile.ID) (*odb.Entry, error) {
	return r.keep(r.Store.Locate(ctx, id))
}

func (r *recorder) Base(ctx context.Context, e *odb.Entry) (*odb.Entry, error) {
	return r.keep(r.Store.Base(ctx, e))
}

// TestPlanClosesEveryEntry: once the plan is closed, no entry the store handed
// out holds its pack: not the links of a chain (the last one included), not
// the entries of objects whose pack is already held.
func TestPlanClosesEveryEntry(t *testing.T) {
	objects := filepath.Join(t.TempDir(), "objects")
	v0, v1, v2 := []byte(text(100, 0)), []byte(text(100, 1)), []byte(text(100, 2))
	pk := newPB()
	pk.base(packfile.Blob, v0)
	b0 := pk.last()
	pk.ref(packfile.Blob, b0, len(v0), v1)
	b1 := pk.last()
	pk.ref(packfile.Blob, b1, len(v1), v2)
	b2 := pk.last()
	pk.install(t, objects, nil)
	src := &recorder{Store: openStore(t, objects)}
	p := newPlan(t, src, Request{Want: []packfile.ID{b2, b0}, Limits: noLimit()})
	if len(src.got) < 4 {
		p.Close()
		t.Fatalf("the plan took %d entries, want b2, b0 and the two links of b2's chain", len(src.got))
	}
	open := 0
	for _, e := range src.got {
		if e.Raw().Size() != 0 {
			open++
		}
	}
	if open != len(p.anchors) {
		t.Errorf("%d entries hold their pack before Close, want %d (the anchors)", open, len(p.anchors))
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	for i, e := range src.got {
		if n := e.Raw().Size(); n != 0 {
			t.Errorf("entry %d (%s at %d) still holds its pack after Close (%d bytes readable)", i, e.ID, e.Offset, n)
		}
	}
}

// TestHaveTreeThatDoesNotParseMarksNothing: a tree of the client's that the
// parser refuses marks none of the links it may have read before the error.
// The control run, with the real parser, shows the tree does reach the walk.
func TestHaveTreeThatDoesNotParseMarksNothing(t *testing.T) {
	f := newFake()
	x := f.put(packfile.Blob, []byte("x\n"))
	tree := f.put(packfile.Tree, treeBody(ent{"f", x}))
	w := f.commitOf([]packfile.ID{x})
	req := Request{Want: []packfile.ID{w}, Have: []packfile.ID{tree}, Limits: noLimit()}

	p := newPlan(t, f, req)
	held := !inPlan(p, x)
	p.Close()
	if !held {
		t.Fatalf("control: blob X is in the plan although the client's tree names it")
	}

	t.Cleanup(func() { parseHaveTree = packfile.ParseObject })
	parseHaveTree = func(ty packfile.Type, data []byte) ([]packfile.Link, error) {
		links, _ := packfile.ParseObject(ty, data)
		return links, errors.New("truncated entry")
	}
	p = newPlan(t, f, req)
	defer p.Close()
	if !inPlan(p, x) {
		t.Errorf("blob X is not in the plan: a tree that did not parse marked what it named")
	}
}

// TestRestFlushesWhatWasConsumed: rest writes the bytes already read before it
// skips the rest, even when the source is longer than the entry and rest fails.
func TestRestFlushesWhatWasConsumed(t *testing.T) {
	var out bytes.Buffer
	v := newVR(context.Background(), bytes.NewReader([]byte("abcdefgh")), &out)
	if c, err := rb(t, v); err != nil || c != 'a' {
		t.Fatalf("ReadByte = %q, %v", c, err)
	}
	err := within(t, func() error { return v.rest(2, false) })
	if err == nil || !strings.Contains(err.Error(), "more than 2 stored bytes") {
		t.Fatalf("rest = %v, want the source refused as longer than the entry", err)
	}
	if out.String() != "a" {
		t.Errorf("out = %q, want %q: the byte read before rest was not written", out.String(), "a")
	}
}
