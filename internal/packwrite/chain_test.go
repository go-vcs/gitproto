package packwrite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"testing"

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
			if len(b.chains) != n {
				t.Errorf("%s, down=%v: %d chains remembered, want %d", name, down, len(b.chains), n)
			}
			if s := b.chains[blobID(n)]; s.open || s.max != 20 || s.work != 20+n*(10+20+linkWork) || s.typ != packfile.Blob {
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
	for _, tc := range []struct {
		max int64
		ok  bool
	}{{1000*chainBytes + recBytes + seenBytes + 72, true}, {1000*chainBytes - 1, false}} {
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

func TestCycleCap(t *testing.T) {
	for _, n := range []int{maxCycles, maxCycles + 1} {
		f := newFake()
		c := &chaos{fake: f}
		b, err := chBuilder(context.Background(), c, Request{Limits: noLimit()})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n && err == nil; i++ {
			x, y := blobID(2*i), blobID(2*i+1)
			f.delta(x, y, int64(100+i*200))
			f.delta(y, x, int64(200+i*200))
			if _, _, err = b.add(x, 0); err == nil {
				_, _, err = b.add(y, 0)
			}
		}
		b.p.Close()
		if n <= maxCycles && err != nil || n > maxCycles && !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("%d cycles: %v", n, err)
		}
		if c.nt > maxCycles {
			t.Errorf("%d cycles: %d Type calls", n, c.nt)
		}
	}
	// the type of a cycle that the source cannot tell
	f := newFake()
	f.delta(blobID(0), blobID(0), 100)
	boom := errors.New("boom")
	if _, err := addOf(t, &chaos{fake: f, failT: 1, err: boom}, blobID(0), 0); !errors.Is(err, boom) || !errors.Is(err, ErrRefused) {
		t.Errorf("%v", err)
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
