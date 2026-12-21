package packwrite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// ---- the chains of stored deltas ----

// chainOver registers n deltas, each over the one before, the first over a blob
// stored whole, and returns the last.
func chainOver(f *fake, n int) packfile.ID {
	f.full(blobID(0), 100)
	for i := 1; i <= n; i++ {
		f.delta(blobID(i), blobID(i-1), int64(100+i*100))
	}
	return blobID(n)
}

// Following the chains costs a Locate per distinct object, not one per link of
// every chain: the deltas here are added from the top of the chain and from
// the bottom, with the bases in the plan or not.
func TestChainIsFollowedOnce(t *testing.T) {
	const n = 3000
	for name, step := range map[string]int{"every delta": 1, "one in three": 3} {
		for _, down := range []bool{false, true} {
			f := newFake()
			chainOver(f, n)
			c := &chaos{fake: f}
			b, err := chBuilder(context.Background(), c, Request{Limits: noLimit()})
			if err != nil {
				t.Fatal(err)
			}
			added := 0
			for i := step; i <= n; i += step {
				k := i
				if down {
					k = n + step - i
				}
				if _, _, err := b.add(blobID(k), packfile.Blob); err != nil {
					t.Fatal(err)
				}
				added++
			}
			b.p.Close()
			if most := added + n + 1; c.nl > most {
				t.Errorf("%s, down=%v: %d Locate calls, want at most %d", name, down, c.nl, most)
			}
			if c.nt != 0 || c.nr != 0 {
				t.Errorf("%s, down=%v: %d Type and %d Read calls", name, down, c.nt, c.nr)
			}
			if len(b.chains) != n+1 {
				t.Errorf("%s, down=%v: %d entries remembered, want %d", name, down, len(b.chains), n+1)
			}
			if s := b.chains[place{0, 100 + n*100}]; s.open || s.max != 20 || s.work != 20+n*(10+20+linkWork) || s.typ != packfile.Blob {
				t.Errorf("%s, down=%v: %+v", name, down, s)
			}
		}
	}
}

// What is remembered of a chain is charged, though its objects are not in the
// plan.
func TestChainIsCharged(t *testing.T) {
	f := newFake()
	top := chainOver(f, 1000)
	const all = 1001*chainBytes + recBytes + seenBytes + 72 // 72: the base of the delta, to resolve
	for _, tc := range []struct {
		max int64
		ok  bool
	}{{all, true}, {all - 1, false}, {1001*chainBytes - 1, false}} {
		lim := noLimit()
		lim.MaxPlanBytes = tc.max
		b, err := chBuilder(context.Background(), &chaos{fake: f}, Request{Limits: lim})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = b.add(top, 0)
		b.p.Close()
		if tc.ok && err != nil || !tc.ok && !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("MaxPlanBytes %d: %v", tc.max, err)
		}
	}
}

// topOnly wants a delta whose base the client has not, and is not sent: it is
// materialised from a chain no object of which is in the plan.
func topOnly(f *fake, top packfile.ID) Request {
	return Request{Want: []packfile.ID{f.commitOf([]packfile.ID{top})}, OfsDelta: true, Limits: noLimit()}
}

func TestChainLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		size, result uint64 // of the delta in the middle of the chain
		ok           bool
	}{
		{"as stored", 10, 20, true},
		{"a result at MaxObjectBytes", 10, 4096, true},
		{"a result over MaxObjectBytes", 10, 4097, false},
		{"a delta over MaxObjectBytes", 4097, 20, false},
		{"a sum over 64 bits", math.MaxUint64, math.MaxUint64, false},
	} {
		f := newFake()
		top := chainOver(f, 4)
		e := f.objs[blobID(2)].entry
		e.Size, e.ResultSize = tc.size, tc.result
		req := topOnly(f, top)
		req.Limits.MaxObjectBytes = 4096
		p, err := NewPlan(context.Background(), f, req)
		if tc.ok {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
				continue
			}
			p.Close()
		} else if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestChainWorkSaturates(t *testing.T) {
	for _, s := range []stored{
		stored{}.over(math.MaxUint64, 1),
		stored{}.over(1, math.MaxUint64),
		stored{work: math.MaxUint64 - 3}.over(1, 1),
		stored{work: math.MaxUint64}.over(0, 0),
	} {
		if s.work != math.MaxUint64 {
			t.Errorf("%+v", s)
		}
	}
	// and no limit accepts it
	f := newFake()
	top := chainOver(f, 2)
	f.objs[blobID(1)].entry.Size = math.MaxUint64
	req := topOnly(f, top)
	req.Limits.MaxObjectBytes = math.MaxInt
	req.Limits.MaxDeltaWork = math.MaxInt64
	if _, err := NewPlan(context.Background(), f, req); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("%v", err)
	}
}

// The source is asked again for what it has to resolve while writing: its own
// refusal comes before the first byte.
func TestMaterialisedDeltaIsAskedOfTheSource(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		fix func(c *chaos, top packfile.ID)
		is  error
	}{
		"missing": {func(c *chaos, top packfile.ID) {
			c.fixType = func(id packfile.ID, ty packfile.Type, ok bool) (packfile.Type, bool) { return ty, ok && id != top }
		}, packfile.ErrNotFound},
		"another type": {func(c *chaos, top packfile.ID) {
			c.fixType = func(id packfile.ID, ty packfile.Type, ok bool) (packfile.Type, bool) {
				if id == top {
					ty = packfile.Tag
				}
				return ty, ok
			}
		}, packfile.ErrCorrupt},
		"refused": {func(c *chaos, top packfile.ID) { c.failT, c.err = 2, boom }, boom}, // 1 is the wanted commit
	} {
		f := newFake()
		top := chainOver(f, 3)
		c := &chaos{fake: f}
		tc.fix(c, top)
		if _, err := chGo(t, context.Background(), c, topOnly(f, top)); !errors.Is(err, ErrRefused) || !errors.Is(err, tc.is) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A chain that comes back to an entry it went through has no end: the store
// cannot read it either.
func TestChainThatGoesRound(t *testing.T) {
	for name, links := range map[string][][2]int{
		"one":              {{0, 0}},
		"two":              {{0, 1}, {1, 0}},
		"after three more": {{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 3}},
	} {
		f := newFake()
		for i, l := range links {
			f.delta(blobID(l[0]), blobID(l[1]), int64(100+i*100))
		}
		c := &chaos{fake: f}
		_, err := addOf(t, c, blobID(0), 0)
		wantCorrupt(t, name, err)
		// and it says so, not that the object has the wrong type
		if err != nil && !strings.Contains(err.Error(), "goes round") {
			t.Errorf("%s: %v", name, err)
		}
		if c.nl != len(links)+1 || c.nt != 0 || c.nr != 0 {
			t.Errorf("%s: %d Locate, %d Type, %d Read calls", name, c.nl, c.nt, c.nr)
		}
	}
}

// A loose object is never a delta.
func TestLooseDelta(t *testing.T) {
	f := newFake()
	chainOver(f, 2)
	for _, i := range []int{1, 2} { // the base of the delta, the delta
		c := &chaos{fake: f, fixLoc: func(e *odb.Entry) { e.Loose = e.ID == blobID(i) }}
		_, err := addOf(t, c, blobID(2), 0)
		wantCorrupt(t, fmt.Sprint(i), err)
	}
}

// The base of an OFS_DELTA that was met already is not asked for again.
func TestOfsBaseIsNotLocatedAgain(t *testing.T) {
	const n = 50
	f := newFake()
	f.full(blobID(0), 100)
	for i := 1; i <= n; i++ {
		f.delta(blobID(i), blobID(0), int64(100+i*100))
		e := f.objs[blobID(i)].entry
		e.Kind, e.BaseOffset = odb.KindOfsDelta, 100
	}
	c := &chaos{fake: f}
	b, err := chBuilder(context.Background(), c, Request{Limits: noLimit()})
	if err != nil {
		t.Fatal(err)
	}
	defer b.p.Close()
	for i := 1; i <= n; i++ {
		if _, _, err := b.add(blobID(i), packfile.Blob); err != nil {
			t.Fatal(err)
		}
		if s := b.chains[place{0, int64(100 + i*100)}]; s.work != 20+10+20+linkWork {
			t.Fatalf("%d: %+v", i, s)
		}
	}
	if c.nl != n+1 {
		t.Errorf("%d Locate calls for %d deltas of one base", c.nl, n)
	}
}

// ver is a version of a file that changes with v.
func ver(v int) []byte { return []byte(text(100, v) + fmt.Sprintf("v%d\n", v)) }

// The base of an OFS_DELTA is the copy in its own pack: what it costs is that
// copy's chain, also when the object is stored whole in another pack, whichever
// of the two the store finds first.
func TestChainStaysInItsPack(t *testing.T) {
	const depth, limit = 200, 200_000 // the chain is about 2.7 MB of work
	for _, tc := range []struct {
		name           string
		second, qFirst bool
	}{{"one copy", false, false}, {"the second copy in an older pack", true, true}, {"the second copy in a newer pack", true, false}} {
		objects := filepath.Join(t.TempDir(), "objects")
		q := newPB()
		if tc.second {
			q.base(packfile.Blob, ver(depth-1))
		}
		tb := treeBody(ent{"f", oid(packfile.Blob, ver(depth))})
		q.base(packfile.Tree, tb)
		q.base(packfile.Commit, commitBody(oid(packfile.Tree, tb), 1700000000))
		want := q.last()
		p := newPB()
		off := p.base(packfile.Blob, ver(0))
		var work int64 = int64(len(ver(0)))
		for v := 1; v <= depth; v++ {
			off = p.ofs(packfile.Blob, off, len(ver(v-1)), ver(v))
			work += int64(len(insertDelta(len(ver(v-1)), ver(v))) + len(ver(v)) + linkWork)
		}
		if tc.qFirst {
			q.install(t, objects, nil)
		}
		p.install(t, objects, nil)
		if !tc.qFirst {
			q.install(t, objects, nil)
		}
		s := openStore(t, objects)
		for _, l := range []struct {
			max int64
			ok  bool
		}{{limit, false}, {work - 1, false}, {work, true}} {
			pl, err := NewPlan(context.Background(), s, Request{Want: []packfile.ID{want},
				Limits: Limits{MaxDeltaWork: l.max, MinReuseRatio: -1}})
			if l.ok {
				if err != nil {
					t.Errorf("%s, MaxDeltaWork %d: %v", tc.name, l.max, err)
					continue
				}
				if _, err := pl.Write(context.Background(), io.Discard); err != nil {
					t.Errorf("%s, MaxDeltaWork %d: planned, then %v", tc.name, l.max, err)
				}
			} else if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
				t.Errorf("%s, MaxDeltaWork %d: %v", tc.name, l.max, err)
			}
		}
	}
}

// deltaWork is what a chain of insertDelta over the first version costs.
func deltaWork(versions ...[]byte) int64 {
	n := len(versions[0])
	for i := 1; i < len(versions); i++ {
		n += len(insertDelta(len(versions[i-1]), versions[i])) + len(versions[i]) + linkWork
	}
	return int64(n)
}

// The store charges Write exactly what the plan counted, over all the objects:
// a limit that is just enough for NewPlan is enough for Write.
func TestWriteIsChargedWhatThePlanCounted(t *testing.T) {
	objects := filepath.Join(t.TempDir(), "objects")
	loose := ver(0)
	h := oid(packfile.Blob, loose).String()
	if err := os.MkdirAll(filepath.Join(objects, h[:2]), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := append([]byte(fmt.Sprintf("blob %d\x00", len(loose))), loose...)
	if err := os.WriteFile(filepath.Join(objects, h[:2], h[2:]), zbytes(raw), 0o444); err != nil {
		t.Fatal(err)
	}
	p := newPB()
	// two chains over the loose blob, one over a packed one, a blob stored whole
	one := p.ref(packfile.Blob, oid(packfile.Blob, loose), len(loose), ver(1))
	p.ofs(packfile.Blob, one, len(ver(1)), ver(2))
	p.ref(packfile.Blob, oid(packfile.Blob, ver(2)), len(ver(2)), ver(3))
	p.ref(packfile.Blob, oid(packfile.Blob, loose), len(loose), ver(4))
	p.base(packfile.Blob, ver(5))
	p.ref(packfile.Blob, oid(packfile.Blob, ver(5)), len(ver(5)), ver(6))
	p.base(packfile.Blob, ver(7))
	tb := treeBody(ent{"a", oid(packfile.Blob, ver(3))}, ent{"b", oid(packfile.Blob, ver(4))},
		ent{"c", oid(packfile.Blob, ver(6))}, ent{"d", oid(packfile.Blob, ver(7))})
	p.base(packfile.Tree, tb)
	p.base(packfile.Commit, commitBody(oid(packfile.Tree, tb), 1700000000))
	p.install(t, objects, nil)
	s := openStore(t, objects)
	work := deltaWork(ver(0), ver(1), ver(2), ver(3)) + deltaWork(ver(0), ver(4)) + deltaWork(ver(5), ver(6))
	req := Request{Want: []packfile.ID{p.last()}, Limits: Limits{MaxDeltaWork: work, MinReuseRatio: -1}}
	pl, err := NewPlan(context.Background(), s, req)
	if err != nil {
		t.Fatal(err)
	}
	if n := pl.Stats().Materialised; n != 3 {
		t.Errorf("%d objects materialised, want 3", n)
	}
	if _, err := pl.Write(context.Background(), io.Discard); err != nil {
		t.Errorf("planned within %d, then %v", work, err)
	}
	req.Limits.MaxDeltaWork--
	if _, err := NewPlan(context.Background(), s, req); !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("one byte less: %v", err)
	}
}

// A pack that arrives between NewPlan and Write, and that the store looks in
// first, holds the object at the end of a chain the plan never saw: Write stops
// at MaxDeltaWork all the same.
func TestPackArrivesAfterPlan(t *testing.T) {
	const depth, limit = 40, 200_000
	root := t.TempDir()
	objects, staged := filepath.Join(root, "objects"), filepath.Join(root, "staged")
	late := newPB()
	off := late.base(packfile.Blob, ver(0))
	for v := 1; v <= depth; v++ {
		off = late.ofs(packfile.Blob, off, len(ver(v-1)), ver(v))
	}
	late.install(t, staged, nil) // first, for a name that sorts first

	p := newPB()
	p.ofs(packfile.Blob, p.base(packfile.Blob, ver(depth-1)), len(ver(depth-1)), ver(depth))
	x := p.last()
	tb := treeBody(ent{"f", x})
	p.base(packfile.Tree, tb)
	p.base(packfile.Commit, commitBody(oid(packfile.Tree, tb), 1700000000))
	p.install(t, objects, nil)

	ctx := context.Background()
	s := openStore(t, objects)
	packOf := func() string {
		e, err := s.Locate(ctx, x)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		return e.Pack
	}
	req := Request{Want: []packfile.ID{p.last()}, Limits: Limits{MaxDeltaWork: limit, MinReuseRatio: -1}}
	pl, err := NewPlan(ctx, s, req)
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	before := packOf()

	files, err := os.ReadDir(filepath.Join(staged, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.Rename(filepath.Join(staged, "pack", f.Name()), filepath.Join(objects, "pack", f.Name())); err != nil {
			t.Fatal(err)
		}
	}
	// an object that is missing makes the store list the directory again
	if _, ok, err := s.Type(ctx, packfile.ID{0xee}); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	if packOf() == before {
		t.Fatal("the store still reads the object from the first pack")
	}
	if _, err := pl.Write(ctx, io.Discard); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("Write went through a chain over MaxDeltaWork: %v", err)
	}
	if _, err := NewPlan(ctx, s, req); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("a new plan: %v", err)
	}
}

// ---- the stack of markTree ----

// leafSpy measures the live heap when leaf is read.
type leafSpy struct {
	*fake
	leaf packfile.ID
	live uint64
}

func (s *leafSpy) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	if id == s.leaf {
		s.live = liveHeap()
	}
	return s.fake.Read(ctx, id, max)
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// A tree the client has, whose entries all name the same subtree, nested: the
// stack must hold each subtree once, or it grows by one fan-out per level, out
// of reach of MaxPlanBytes.
func TestMarkTreeStackIsCharged(t *testing.T) {
	const fan, depth, limit = 20000, 30, 1 << 20
	f := newFake()
	leaf := f.put(packfile.Tree, treeBody(ent{"x", f.put(packfile.Blob, []byte("x"))}))
	cur := leaf
	for d := 0; d < depth; d++ {
		var b bytes.Buffer
		for i := 0; i < fan; i++ {
			fmt.Fprintf(&b, "40000 %06d\x00", i)
			b.Write(cur[:])
		}
		fmt.Fprintf(&b, "40000 z%05d\x00", d) // each level is another tree
		b.Write(cur[:])
		cur = f.put(packfile.Tree, b.Bytes())
	}
	want := f.commitOf(nil)
	spy := &leafSpy{fake: f, leaf: leaf}
	before := liveHeap()
	p, err := NewPlan(context.Background(), spy, Request{Want: []packfile.ID{want}, Have: []packfile.ID{cur},
		Limits: Limits{MaxPlanBytes: limit, MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if spy.live == 0 {
		t.Fatal("the leaf was never read")
	}
	// one level's links are live while it is parsed; thirty are not
	if grown := int64(spy.live) - int64(before); grown > 4*limit {
		t.Errorf("%d live bytes for a plan limited to %d", grown, limit)
	}
}
