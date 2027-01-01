package packwrite

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// chaos wraps the fake source: it counts the calls, fails the k-th one of a
// method, rewrites what a call returns, and notes the calls made after the plan
// went over its byte limit (a plan that stops at the first excess makes none).
type chaos struct {
	*fake
	b                   *builder
	limit               int64
	late                int
	nr, nl, nt          int
	failR, failL, failT int
	err                 error
	reads               map[packfile.ID]int
	fixLoc              func(*odb.Entry)
	fixType             func(id packfile.ID, t packfile.Type, ok bool) (packfile.Type, bool)
	fixRead             func(id packfile.ID, t packfile.Type, d []byte) (packfile.Type, []byte)
}

func (c *chaos) note() {
	if c.b != nil && c.limit > 0 && c.b.bytes > c.limit {
		c.late++
	}
}

func (c *chaos) Locate(ctx context.Context, id packfile.ID) (*odb.Entry, error) {
	return c.entry(func() (*odb.Entry, error) { return c.fake.Locate(ctx, id) })
}

// Base counts, and fails, as one more Locate.
func (c *chaos) Base(ctx context.Context, e *odb.Entry) (*odb.Entry, error) {
	return c.entry(func() (*odb.Entry, error) { return c.fake.Base(ctx, e) })
}

func (c *chaos) entry(get func() (*odb.Entry, error)) (*odb.Entry, error) {
	c.nl++
	c.note()
	if c.nl == c.failL {
		return nil, c.err
	}
	e, err := get()
	if err == nil && c.fixLoc != nil {
		c.fixLoc(e)
	}
	return e, err
}

func (c *chaos) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	c.nr++
	c.note()
	if c.reads == nil {
		c.reads = map[packfile.ID]int{}
	}
	c.reads[id]++
	if c.nr == c.failR {
		return 0, nil, c.err
	}
	t, d, err := c.fake.Read(ctx, id, max)
	if err == nil && c.fixRead != nil {
		t, d = c.fixRead(id, t, d)
	}
	return t, d, err
}

func (c *chaos) ReadWithin(ctx context.Context, id packfile.ID, max int, _ *int64) (packfile.Type, []byte, error) {
	return c.Read(ctx, id, max)
}

func (c *chaos) Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	c.nt++
	c.note()
	if c.nt == c.failT {
		return 0, false, c.err
	}
	t, ok, err := c.fake.Type(ctx, id)
	if err == nil && c.fixType != nil {
		t, ok = c.fixType(id, t, ok)
	}
	return t, ok, err
}

// chBuilder is the builder NewPlan makes, with the source c.
func chBuilder(ctx context.Context, c *chaos, req Request) (*builder, error) {
	lim, err := req.Limits.norm()
	if err != nil {
		return nil, err
	}
	p := &Plan{src: c, lim: lim, ofs: req.OfsDelta}
	b := newBuilder(ctx, c, lim, p)
	c.b = b
	return b, nil
}

// chGo plans with the builder itself (so no end-of-plan context check helps),
// turning a panic into a failure.
func chGo(t *testing.T, ctx context.Context, c *chaos, req Request) (*builder, error) {
	t.Helper()
	b, err := chBuilder(ctx, c, req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()
	err = b.build(req)
	b.p.Close()
	return b, err
}

func chSet(b *builder) map[packfile.ID]packfile.Type {
	m := map[packfile.ID]packfile.Type{}
	for _, r := range b.p.recs {
		m[r.id] = packfile.Type(r.typ)
	}
	return m
}

type chEnt struct {
	mode, name string
	id         packfile.ID
}

func chTree(es ...chEnt) []byte {
	var b bytes.Buffer
	for _, e := range es {
		fmt.Fprintf(&b, "%s %s\x00", e.mode, e.name)
		b.Write(e.id[:])
	}
	return b.Bytes()
}

func chTag(obj packfile.ID, typ string) []byte {
	return []byte(fmt.Sprintf("object %s\ntype %s\ntag t\ntagger A <a@example.com> 1 +0000\n\nm\n", obj, typ))
}

// scn is a small repository: two commits, a subtree shared by their trees, a
// stored delta whose base is in the pack, and a chain of tags.
type scn struct {
	f                                 *fake
	c1, c2, tg, tg2, tgx, t1, t2, s   packfile.ID
	b1, b2, b3, b4, th, gone, goneTag packfile.ID
}

func newScn() *scn {
	f := newFake()
	s := &scn{f: f}
	s.b1 = f.put(packfile.Blob, []byte("one"))
	s.b2 = blobID(102)
	f.delta(s.b2, s.b1, 300)
	s.b3 = blobID(103)
	f.full(s.b3, 100)
	s.b4 = f.put(packfile.Blob, []byte("four"))
	s.th = f.put(packfile.Tree, chTree(chEnt{"100644", "h", s.b4}))
	s.s = f.put(packfile.Tree, chTree(chEnt{"100644", "s1", s.b1}))
	s.t1 = f.put(packfile.Tree, chTree(chEnt{"100644", "a", s.b1}, chEnt{"40000", "d", s.s}))
	s.t2 = f.put(packfile.Tree, chTree(chEnt{"100644", "a", s.b2}, chEnt{"40000", "d", s.s}, chEnt{"100644", "z", s.b3}))
	s.c1 = f.put(packfile.Commit, commitBody(s.t1, 100))
	s.c2 = f.put(packfile.Commit, commitBody(s.t2, 200, s.c1))
	s.tg = f.put(packfile.Tag, chTag(s.c2, "commit"))
	s.tg2 = f.put(packfile.Tag, chTag(s.tg, "tag"))
	s.tgx = f.put(packfile.Tag, chTag(s.c1, "commit"))
	s.gone = oid(packfile.Commit, []byte("gone"))
	s.goneTag = oid(packfile.Tag, []byte("gone"))
	return s
}

func (s *scn) req(have bool) Request {
	r := Request{
		Want:       []packfile.ID{s.tg2, s.b3, s.s},
		IncludeTag: true,
		TagRefs: func(y func(tag, peeled packfile.ID) bool) {
			if !y(s.tgx, s.c1) || !y(s.tg2, s.c2) {
				return
			}
			y(s.goneTag, s.gone)
		},
		Limits: Limits{MinReuseRatio: -1},
	}
	if have {
		r.Have = []packfile.ID{s.tgx, s.b4, s.th, s.gone}
	}
	return r
}

func TestChaosFailAtEveryCall(t *testing.T) {
	for _, have := range []bool{false, true} {
		s := newScn()
		req := s.req(have)
		base := &chaos{fake: s.f}
		b, err := chGo(t, context.Background(), base, req)
		if err != nil {
			t.Fatal(err)
		}
		want := chSet(b)
		if len(want) < 5 {
			t.Fatalf("have=%v: only %d objects", have, len(want))
		}
		type meth struct {
			name string
			n    int
			set  func(c *chaos, k int)
		}
		for _, m := range []meth{
			{"read", base.nr, func(c *chaos, k int) { c.failR = k }},
			{"locate", base.nl, func(c *chaos, k int) { c.failL = k }},
			{"type", base.nt, func(c *chaos, k int) { c.failT = k }},
		} {
			if m.n == 0 {
				t.Fatalf("have=%v: no %s call", have, m.name)
			}
			for k := 1; k <= m.n; k++ {
				boom := errors.New("boom")
				c := &chaos{fake: s.f, err: boom}
				m.set(c, k)
				b, err := chGo(t, context.Background(), c, req)
				switch {
				case err == nil && !have:
					t.Errorf("%s %d/%d: no error", m.name, k, m.n)
				case err == nil:
					for id, ty := range want {
						if chSet(b)[id] != ty {
							t.Errorf("have: %s %d/%d: %s is missing from the plan", m.name, k, m.n, id)
						}
					}
				case !errors.Is(err, ErrRefused) || !errors.Is(err, boom):
					t.Errorf("have=%v %s %d/%d: %v", have, m.name, k, m.n, err)
				}
				c = &chaos{fake: s.f, err: context.Canceled}
				m.set(c, k)
				_, err = chGo(t, context.Background(), c, req)
				if !errors.Is(err, context.Canceled) || errors.Is(err, ErrRefused) {
					t.Errorf("have=%v %s %d/%d cancelled: %v", have, m.name, k, m.n, err)
				}
			}
		}
	}
}

func TestChaosEachObjectIsReadOnce(t *testing.T) {
	for _, have := range []bool{false, true} {
		s := newScn()
		c := &chaos{fake: s.f}
		if _, err := chGo(t, context.Background(), c, s.req(have)); err != nil {
			t.Fatal(err)
		}
		for id, n := range c.reads {
			if n > 1 {
				t.Errorf("have=%v: %s read %d times", have, id, n)
			}
		}
	}
}

func TestChaosStopsAtTheFirstExcess(t *testing.T) {
	for _, have := range []bool{false, true} {
		s := newScn()
		req := s.req(have)
		b, err := chGo(t, context.Background(), &chaos{fake: s.f}, req)
		if err != nil {
			t.Fatal(err)
		}
		total := b.bytes
		if total < 500 {
			t.Fatalf("only %d bytes charged", total)
		}
		for limit := int64(1); limit <= total; limit++ {
			c := &chaos{fake: s.f, limit: limit}
			r := req
			r.Limits.MaxPlanBytes = limit
			_, err := chGo(t, context.Background(), c, r)
			if limit == total {
				if err != nil {
					t.Fatalf("have=%v limit=%d: %v", have, limit, err)
				}
				continue
			}
			if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
				t.Fatalf("have=%v limit=%d of %d: %v", have, limit, total, err)
			}
			if c.late != 0 {
				t.Fatalf("have=%v limit=%d of %d: %d source calls after the excess", have, limit, total, c.late)
			}
		}
	}
}

func TestChaosMaxObjects(t *testing.T) {
	s := newScn()
	req := s.req(false)
	b, err := chGo(t, context.Background(), &chaos{fake: s.f}, req)
	if err != nil {
		t.Fatal(err)
	}
	n := len(b.p.recs)
	for limit := 1; limit <= n; limit++ {
		req.Limits.MaxObjects = limit
		c := &chaos{fake: s.f}
		_, err := chGo(t, context.Background(), c, req)
		if limit == n {
			if err != nil {
				t.Fatalf("limit=%d: %v", limit, err)
			}
		} else if !errors.Is(err, packfile.ErrLimit) {
			t.Fatalf("limit=%d of %d: %v", limit, n, err)
		}
	}
}

// errCtx is a context that counts its Err calls and is cancelled or not.
type errCtx struct {
	context.Context
	cancelled bool
	calls     int
}

func (c *errCtx) Err() error {
	c.calls++
	if c.cancelled {
		return context.Canceled
	}
	return nil
}

func TestChaosCancelAtEveryTick(t *testing.T) {
	for _, have := range []bool{false, true} {
		s := newScn()
		req := s.req(have)
		ctx := &errCtx{Context: context.Background()}
		b, err := chGo(t, ctx, &chaos{fake: s.f}, req)
		if err != nil {
			t.Fatal(err)
		}
		if ctx.calls != 0 {
			t.Fatalf("have=%v: the context was asked %d times in %d ticks", have, ctx.calls, b.tick)
		}
		n := b.tick
		if n < 10 {
			t.Fatalf("only %d ticks", n)
		}
		for j := 1; j <= n; j++ {
			ctx := &errCtx{Context: context.Background(), cancelled: true}
			c := &chaos{fake: s.f}
			b, err := chBuilder(ctx, c, req)
			if err != nil {
				t.Fatal(err)
			}
			b.tick = 4096 - j
			err = func() (err error) {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("panic: %v", r)
					}
				}()
				return b.build(req)
			}()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("have=%v tick %d of %d: %v", have, j, n, err)
			}
			if ctx.calls != 1 {
				t.Fatalf("have=%v tick %d of %d: context asked %d times", have, j, n, ctx.calls)
			}
		}
	}
}

func TestNewPlanChecksTheContextAtTheEnd(t *testing.T) {
	s := newScn()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p, err := NewPlan(ctx, s.f, s.req(false))
	if !errors.Is(err, context.Canceled) || p != nil {
		t.Fatalf("%v %v", p, err)
	}
}

func TestNewPlanRefusesBadLimits(t *testing.T) {
	s := newScn()
	for name, lim := range map[string]Limits{
		"objects":   {MaxObjects: -1},
		"bytes":     {MaxPlanBytes: -1},
		"depth":     {MaxDeltaDepth: -1},
		"object":    {MaxObjectBytes: -1},
		"work":      {MaxDeltaWork: -1},
		"ratio":     {MinReuseRatio: 1.01},
		"ratio big": {MinReuseRatio: 7},
	} {
		p, err := NewPlan(context.Background(), s.f, Request{Want: []packfile.ID{s.c1}, Limits: lim})
		if !errors.Is(err, ErrRefused) || p != nil {
			t.Errorf("%s: %v %v", name, p, err)
		}
		if _, err := lim.norm(); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: norm %v", name, err)
		}
	}
	l, err := Limits{MinReuseRatio: 1}.norm()
	if err != nil || l.MinReuseRatio != 1 {
		t.Errorf("%+v %v", l, err)
	}
	l, err = Limits{MinReuseRatio: -1, MaxObjects: 1<<31 - 1, MaxDeltaDepth: 1 << 20}.norm()
	if err != nil || l.MaxObjects != 1<<30 || l.MaxDeltaDepth != maxDeltaDepthCap || l.MinReuseRatio != -1 {
		t.Errorf("%+v %v", l, err)
	}
	l, err = Limits{}.norm()
	if err != nil || l.MaxObjects != defMaxObjects || l.MaxPlanBytes != defMaxPlanBytes || l.MaxDeltaDepth != defMaxDeltaDepth ||
		l.MaxObjectBytes != defMaxObjectBytes || l.MaxDeltaWork != defMaxDeltaWork || l.MinReuseRatio != defMinReuseRatio {
		t.Errorf("%+v %v", l, err)
	}
}

func TestRefuse(t *testing.T) {
	err := refuse("what", nil)
	if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "what") {
		t.Errorf("%v", err)
	}
	if err := refuse("x", context.DeadlineExceeded); err != context.DeadlineExceeded {
		t.Errorf("%v", err)
	}
	e := errors.New("e")
	if err := refuse("x", e); !errors.Is(err, ErrRefused) || !errors.Is(err, e) {
		t.Errorf("%v", err)
	}
}

func TestCommitTime(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int64
	}{
		{"plain", "tree x\nauthor A <a@e> 1 +0000\ncommitter A <a@e> 123 +0100\n\nmsg\n", 123},
		{"no committer", "tree x\n\nmsg\n", 0},
		{"no angle", "tree x\ncommitter A 5 +0000\n\nm", 0},
		{"no fields", "tree x\ncommitter A <a@e>\n\nm", 0},
		{"not a number", "tree x\ncommitter A <a@e> xyz +0000\n\nm", 0},
		{"no newline", "tree x\ncommitter A <a@e> 77 +0000", 77},
		{"negative", "tree x\ncommitter A <a@e> -5 +0000\n", -5},
		{"after author", "tree x\nauthor A <a@e> 9 +0000\ncommitter A <a@e> 8 +0000\n\nm", 8},
		// the author's time is not the committer's, even when it is the
		// first line read
		{"author only", "author A <a@e> 9 +0000\n\nm", 0},
		// ParseInt answers the largest int64 with its error, not 0
		{"out of range", "tree x\ncommitter A <a@e> 99999999999999999999 +0000\n", 0},
		// the line ends at its newline: a '>' in the message is not the
		// committer's
		{"angle in message", "tree x\ncommitter A <a@e> 1700 +0000\n\nif a > 5 b\n", 1700},
	} {
		if got := commitTime([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestHeapOrder(t *testing.T) {
	a := &cnode{when: 5, seq: 2}
	b := &cnode{when: 5, seq: 1}
	c := &cnode{when: 6, seq: 9}
	h := cheap{a, b, c}
	if !h.Less(1, 0) || h.Less(0, 1) {
		t.Error("equal dates must go by seq")
	}
	if !h.Less(2, 1) || h.Less(1, 2) {
		t.Error("newer first")
	}
	var q cheap
	for _, n := range []*cnode{a, b, c} {
		heap.Push(&q, n)
	}
	if heap.Pop(&q) != c || heap.Pop(&q) != b || heap.Pop(&q) != a {
		t.Error("pop order")
	}
}

// ---- add, with a source that lies ----

func addOf(t *testing.T, c *chaos, id packfile.ID, want packfile.Type) (*builder, error) {
	t.Helper()
	b, err := chBuilder(context.Background(), c, Request{Limits: Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()
	_, _, err = b.add(id, want)
	b.p.Close()
	return b, err
}

func TestAddCheckedEntries(t *testing.T) {
	id := blobID(1)
	for _, tc := range []struct {
		name string
		fix  func(e *odb.Entry)
		ok   bool
	}{
		{"as stored", func(e *odb.Entry) {}, true},
		{"header 0", func(e *odb.Entry) { e.HeaderLen = 0 }, false},
		{"header 1", func(e *odb.Entry) { e.HeaderLen = 1 }, true},
		{"header 64", func(e *odb.Entry) { e.HeaderLen = 64 }, true},
		{"header 65", func(e *odb.Entry) { e.HeaderLen = 65 }, false},
		{"header -3", func(e *odb.Entry) { e.HeaderLen = -3 }, false},
		{"data -1", func(e *odb.Entry) { e.DataLen = -1 }, false},
		{"data 0", func(e *odb.Entry) { e.DataLen = 0 }, true},
		{"offset -1", func(e *odb.Entry) { e.Offset = -1 }, false},
		{"offset 0", func(e *odb.Entry) { e.Offset = 0 }, true},
		{"other id", func(e *odb.Entry) { e.ID = blobID(2) }, false},
		{"kind 0", func(e *odb.Entry) { e.Kind = 0 }, false},
		{"kind 5", func(e *odb.Entry) { e.Kind = 5 }, false},
		{"kind 8", func(e *odb.Entry) { e.Kind = 8 }, false},
		{"a tree", func(e *odb.Entry) { e.Kind = int(packfile.Tree) }, true},
	} {
		f := newFake()
		f.full(id, 100)
		c := &chaos{fake: f, fixLoc: tc.fix}
		b, err := addOf(t, c, id, 0)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !tc.ok && (!errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrCorrupt)) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.ok && len(b.p.recs) != 1 {
			t.Errorf("%s: %d records", tc.name, len(b.p.recs))
		}
	}
}

func TestAddDeltaTypes(t *testing.T) {
	base, d := blobID(1), blobID(2)
	for _, tc := range []struct {
		name  string
		t     packfile.Type // how the base is stored
		found bool
		want  packfile.Type
		ok    bool
	}{
		{"blob", packfile.Blob, true, 0, true},
		{"commit", packfile.Commit, true, packfile.Commit, true},
		{"tag", packfile.Tag, true, 0, true},
		{"zero", 0, true, 0, false},
		{"five", 5, true, 0, false},
		{"missing", packfile.Blob, false, 0, false},
		{"not the wanted type", packfile.Blob, true, packfile.Tree, false},
	} {
		f := newFake()
		f.delta(d, base, 300)
		if tc.found {
			f.full(base, 100)
			f.objs[base].entry.Kind = int(tc.t)
		}
		c := &chaos{fake: f}
		b, err := addOf(t, c, d, tc.want)
		if tc.ok && (err != nil || packfile.Type(b.p.recs[0].typ) != tc.t) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !tc.ok && !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if c.nt != 0 {
			t.Errorf("%s: %d Type calls, each a walk of a whole chain", tc.name, c.nt)
		}
	}
	// locating the base fails, or gives another object
	f := newFake()
	f.full(base, 100)
	f.delta(d, base, 300)
	boom := errors.New("boom")
	c := &chaos{fake: f, failL: 2, err: boom}
	if _, err := addOf(t, c, d, 0); !errors.Is(err, boom) || !errors.Is(err, ErrRefused) {
		t.Errorf("%v", err)
	}
	c = &chaos{fake: f, fixLoc: func(e *odb.Entry) {
		if e.ID == base {
			e.ID = blobID(3)
		}
	}}
	_, err := addOf(t, c, d, 0)
	wantCorrupt(t, "another base", err)
}

func TestAddSeenObjects(t *testing.T) {
	f := newFake()
	id := f.put(packfile.Blob, []byte("x"))
	c := &chaos{fake: f}
	b, err := chBuilder(context.Background(), c, Request{Limits: Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	if i, added, err := b.add(id, packfile.Blob); err != nil || !added || i != 0 {
		t.Fatal(i, added, err)
	}
	if i, added, err := b.add(id, packfile.Blob); err != nil || added || i != 0 {
		t.Fatal(i, added, err)
	}
	if _, added, err := b.add(id, 0); err != nil || added {
		t.Fatal(added, err)
	}
	if _, added, err := b.add(id, packfile.Tree); added || !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatal(added, err)
	}
	if n := c.nl; n != 1 {
		t.Errorf("%d Locate calls", n)
	}
	// what the client has is never an error, whatever the type asked
	other := f.put(packfile.Blob, []byte("y"))
	if fresh, err := b.markUnint(other); !fresh || err != nil {
		t.Fatal(fresh, err)
	}
	if fresh, err := b.markUnint(other); fresh || err != nil {
		t.Fatal(fresh, err)
	}
	if i, added, err := b.add(other, packfile.Tree); err != nil || added || i != -1 {
		t.Fatal(i, added, err)
	}
	b.p.Close()
}

func TestAddTooManyPacks(t *testing.T) {
	f := newFake()
	c := &chaos{fake: f, fixLoc: func(e *odb.Entry) { e.Pack = e.ID.String() }}
	b, err := chBuilder(context.Background(), c, Request{Limits: Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.p.Close()
	for i := 0; i < 1<<16; i++ {
		id := blobID(i)
		f.full(id, 100)
		_, _, err := b.add(id, 0)
		if i < 1<<16-1 {
			if err != nil {
				t.Fatalf("pack %d: %v", i, err)
			}
			continue
		}
		if !errors.Is(err, packfile.ErrLimit) || !errors.Is(err, ErrRefused) {
			t.Fatalf("pack %d: %v", i, err)
		}
	}
	// an object of a pack already known needs no new slot
	f.full(blobID(1<<16), 100)
	c.fixLoc = func(e *odb.Entry) { e.Pack = blobID(0).String() }
	if _, _, err := b.add(blobID(1<<16), 0); err != nil {
		t.Fatal(err)
	}
}

// ---- the walk, with objects that are not what they claim ----

func plan(t *testing.T, f *fake, req Request, fix ...func(*chaos)) (*builder, error) {
	t.Helper()
	c := &chaos{fake: f}
	for _, fn := range fix {
		fn(c)
	}
	req.Limits.MinReuseRatio = -1
	return chGo(t, context.Background(), c, req)
}

func wantCorrupt(t *testing.T, name string, err error) {
	t.Helper()
	if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrCorrupt) {
		t.Errorf("%s: %v", name, err)
	}
}

func TestWalkRefusesObjectsThatLie(t *testing.T) {
	s := newScn()
	f := s.f
	junkTag := f.put(packfile.Tag, []byte("junk"))
	junkCommit := f.put(packfile.Commit, []byte("junk"))
	junkTree := f.put(packfile.Tree, []byte("junk"))
	blobParent := f.put(packfile.Commit, commitBody(s.t1, 300, s.b1))
	missingParent := f.put(packfile.Commit, commitBody(s.t1, 300, s.gone))
	asBlob := func(target packfile.ID) func(*chaos) {
		return func(c *chaos) {
			c.fixRead = func(id packfile.ID, t packfile.Type, d []byte) (packfile.Type, []byte) {
				if id == target {
					return packfile.Blob, d
				}
				return t, d
			}
		}
	}
	for name, tc := range map[string]struct {
		want []packfile.ID
		fix  []func(*chaos)
	}{
		"tag read as a blob":       {[]packfile.ID{s.tg}, []func(*chaos){asBlob(s.tg)}},
		"tree read as a blob":      {[]packfile.ID{s.s}, []func(*chaos){asBlob(s.s)}},
		"commit read as a blob":    {[]packfile.ID{s.c1}, []func(*chaos){asBlob(s.c1)}},
		"tree of a commit as blob": {[]packfile.ID{s.c1}, []func(*chaos){asBlob(s.t1)}},
		"junk tag":                 {[]packfile.ID{junkTag}, nil},
		"junk commit":              {[]packfile.ID{junkCommit}, nil},
		"junk tree":                {[]packfile.ID{junkTree}, nil},
		"a parent that is a blob":  {[]packfile.ID{blobParent}, nil},
		"a missing parent":         {[]packfile.ID{missingParent}, nil},
	} {
		_, err := plan(t, f, Request{Want: tc.want}, tc.fix...)
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
		if name != "a missing parent" {
			wantCorrupt(t, name, err)
		}
	}
	// the junk tag error is the parser's, not the generic one
	_, err := plan(t, f, Request{Want: []packfile.ID{junkTag}})
	_, perr := packfile.ParseObject(packfile.Tag, []byte("junk"))
	if perr == nil || !strings.Contains(err.Error(), perr.Error()) {
		t.Errorf("%v does not carry %v", err, perr)
	}
	_, err = plan(t, f, Request{Want: []packfile.ID{junkCommit}})
	_, perr = packfile.ParseObject(packfile.Commit, []byte("junk"))
	if perr == nil || !strings.Contains(err.Error(), perr.Error()) {
		t.Errorf("%v does not carry %v", err, perr)
	}
}

func TestWalkToleratesTheClientsBrokenHistory(t *testing.T) {
	s := newScn()
	f := s.f
	f.put(packfile.Tree, []byte("junk"))
	junkCommit := f.put(packfile.Commit, []byte("junk"))
	junkTag := f.put(packfile.Tag, []byte("junk"))
	haveMissingParent := f.put(packfile.Commit, commitBody(s.t1, 150, s.gone))
	haveBlobParent := f.put(packfile.Commit, commitBody(s.t1, 160, s.b1))
	for name, have := range map[string][]packfile.ID{
		"a junk commit":               {junkCommit},
		"a junk tag":                  {junkTag},
		"a commit missing a parent":   {haveMissingParent},
		"a commit with a blob parent": {haveBlobParent},
		"an unknown object":           {s.gone},
		"a tag of an unknown":         {s.goneTag},
	} {
		b, err := plan(t, f, Request{Want: []packfile.ID{s.c2}, Have: have})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if _, ok := chSet(b)[s.c2]; !ok {
			t.Errorf("%s: the wanted commit is not in the plan", name)
		}
	}
	// a have that is a commit of the history cuts it short: c1 is not sent
	b, err := plan(t, f, Request{Want: []packfile.ID{s.c2}, Have: []packfile.ID{haveMissingParent, s.c1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := chSet(b)[s.c1]; ok {
		t.Error("c1 is sent though the client has it")
	}
	// but a wanted commit that is not readable is refused
	_, err = plan(t, f, Request{Want: []packfile.ID{s.c2}, Have: []packfile.ID{s.c1}}, func(c *chaos) {
		c.fixRead = func(id packfile.ID, t packfile.Type, d []byte) (packfile.Type, []byte) {
			if id == s.t2 {
				return packfile.Blob, d
			}
			return t, d
		}
	})
	wantCorrupt(t, "tree as blob", err)
}

func chTags(f *fake, n int, last packfile.ID, typ string) []packfile.ID {
	var out []packfile.ID
	cur := last
	for i := 0; i < n; i++ {
		body := chTag(cur, typ)
		body = append(body, byte('a'+i%26))
		for k := 0; k < i/26; k++ {
			body = append(body, 'z')
		}
		cur = f.put(packfile.Tag, body)
		out = append(out, cur)
		typ = "tag"
	}
	return out // out[len-1] is the head
}

func TestTagChainBounds(t *testing.T) {
	for _, tc := range []struct {
		n  int
		ok bool
	}{{1, true}, {64, true}, {65, false}} {
		s := newScn()
		tags := chTags(s.f, tc.n, s.c1, "commit")
		head := tags[len(tags)-1]
		_, err := plan(t, s.f, Request{Want: []packfile.ID{head}})
		if tc.ok != (err == nil) {
			t.Errorf("want a chain of %d: %v", tc.n, err)
		}
		if !tc.ok && !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("want a chain of %d: %v", tc.n, err)
		}
		// the same chain, asked for by include-tag
		b, err := plan(t, s.f, Request{Want: []packfile.ID{s.c1}, IncludeTag: true, TagRefs: func(y func(tag, peeled packfile.ID) bool) {
			y(head, s.c1)
		}})
		if tc.ok != (err == nil) {
			t.Errorf("include-tag of %d: %v", tc.n, err)
		}
		if tc.ok {
			if got := 0; true {
				for _, ty := range chSet(b) {
					if ty == packfile.Tag {
						got++
					}
				}
				if got != tc.n {
					t.Errorf("include-tag of %d adds %d tags", tc.n, got)
				}
			}
		} else if !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("include-tag of %d: %v", tc.n, err)
		}
		// the client's chain
		b, err = plan(t, s.f, Request{Want: []packfile.ID{s.c2}, Have: []packfile.ID{head}})
		if err != nil {
			t.Fatal(err)
		}
		_, sent := chSet(b)[s.c1]
		if sent == tc.ok {
			t.Errorf("have a chain of %d: c1 sent=%v", tc.n, sent)
		}
	}
}

func TestIncludeTagCases(t *testing.T) {
	s := newScn()
	f := s.f
	other := f.put(packfile.Commit, commitBody(s.t1, 50))
	otherTag := f.put(packfile.Tag, chTag(other, "commit"))
	run := func(req Request) map[packfile.ID]packfile.Type {
		t.Helper()
		b, err := plan(t, f, req)
		if err != nil {
			t.Fatal(err)
		}
		return chSet(b)
	}
	refs := func(pairs ...packfile.ID) func(func(tag, peeled packfile.ID) bool) {
		return func(y func(tag, peeled packfile.ID) bool) {
			for i := 0; i < len(pairs); i += 2 {
				if !y(pairs[i], pairs[i+1]) {
					return
				}
			}
		}
	}
	// the peeled object is not in the pack: the tag is not
	got := run(Request{Want: []packfile.ID{s.c1}, IncludeTag: true, TagRefs: refs(otherTag, other)})
	if _, ok := got[otherTag]; ok {
		t.Error("a tag of an object that is not sent was added")
	}
	// the client has the peeled object
	got = run(Request{Want: []packfile.ID{s.c2}, Have: []packfile.ID{s.c1}, IncludeTag: true, TagRefs: refs(s.tgx, s.c1)})
	if _, ok := got[s.tgx]; ok {
		t.Error("a tag of an object the client has was added")
	}
	// without IncludeTag, or without refs
	got = run(Request{Want: []packfile.ID{s.c1}, TagRefs: refs(s.tgx, s.c1)})
	if _, ok := got[s.tgx]; ok {
		t.Error("a tag was added without include-tag")
	}
	got = run(Request{Want: []packfile.ID{s.c1}, IncludeTag: true})
	if len(got) != 4 {
		t.Errorf("%d objects", len(got))
	}
	// a tag that is already wanted costs no read, and the yield stops on error
	c := &chaos{fake: f}
	if _, err := chGo(t, context.Background(), c, Request{Want: []packfile.ID{s.tg2}, IncludeTag: true, TagRefs: refs(s.tg2, s.c2, s.tg, s.c2), Limits: Limits{MinReuseRatio: -1}}); err != nil {
		t.Fatal(err)
	}
	for id, n := range c.reads {
		if n > 1 {
			t.Errorf("%s read %d times", id, n)
		}
	}
	// a failing tag stops the refs
	calls := 0
	_, err := plan(t, f, Request{Want: []packfile.ID{s.c1}, IncludeTag: true, TagRefs: func(y func(tag, peeled packfile.ID) bool) {
		junk := f.put(packfile.Tag, []byte("junk"))
		for _, tag := range []packfile.ID{junk, s.tgx, s.tgx} {
			calls++
			if !y(tag, s.c1) {
				return
			}
		}
	}})
	wantCorrupt(t, "junk tag in refs", err)
	if calls != 1 {
		t.Errorf("the refs were walked %d times after the failure", calls)
	}
}

func TestMaxObjectBytesOfAMaterialisedObject(t *testing.T) {
	f := newFake()
	id := f.put(packfile.Blob, bytes.Repeat([]byte("x"), 100))
	for _, tc := range []struct {
		max int
		ok  bool
	}{{100, true}, {99, false}} {
		_, err := plan(t, f, Request{Want: []packfile.ID{id}, Limits: Limits{MaxObjectBytes: tc.max}})
		if tc.ok && err != nil {
			t.Errorf("%d: %v", tc.max, err)
		}
		if !tc.ok && !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("%d: %v", tc.max, err)
		}
	}
}

// ---- the commit set against plain reachability ----

func TestCommitSetIsReachabilityDifference(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for round := 0; round < 400; round++ {
		f := newFake()
		n := 3 + rng.Intn(14)
		ids := make([]packfile.ID, n)
		par := make([][]int, n)
		for i := 0; i < n; i++ {
			blob := f.put(packfile.Blob, []byte(fmt.Sprint("b", round, i)))
			tree := f.put(packfile.Tree, treeBody(ent{"f", blob}))
			var ps []packfile.ID
			if i > 0 {
				used := map[int]bool{}
				for k := 1 + rng.Intn(2); k > 0; k-- {
					p := rng.Intn(i)
					if !used[p] {
						used[p] = true
						par[i] = append(par[i], p)
						ps = append(ps, ids[p])
					}
				}
			}
			ids[i] = f.put(packfile.Commit, commitBody(tree, 1700000000+i*10, ps...))
		}
		reach := func(from []int) map[int]bool {
			out := map[int]bool{}
			st := append([]int(nil), from...)
			for len(st) > 0 {
				x := st[len(st)-1]
				st = st[:len(st)-1]
				if out[x] {
					continue
				}
				out[x] = true
				st = append(st, par[x]...)
			}
			return out
		}
		var wants, haves []int
		var req Request
		for k := 1 + rng.Intn(3); k > 0; k-- {
			w := rng.Intn(n)
			wants = append(wants, w)
			req.Want = append(req.Want, ids[w])
		}
		for k := rng.Intn(4); k > 0; k-- {
			h := rng.Intn(n)
			haves = append(haves, h)
			req.Have = append(req.Have, ids[h])
		}
		rw, rh := reach(wants), reach(haves)
		b, err := plan(t, f, req)
		if err != nil {
			t.Fatal(err)
		}
		got := chSet(b)
		for i := 0; i < n; i++ {
			_, in := got[ids[i]]
			if want := rw[i] && !rh[i]; in != want {
				t.Fatalf("round %d: commit %d in=%v, want %v (wants %v haves %v parents %v)", round, i, in, want, wants, haves, par)
			}
		}
		commits := 0
		for _, ty := range got {
			if ty == packfile.Commit {
				commits++
			}
		}
		if commits != len(rw)-countBoth(rw, rh) {
			t.Fatalf("round %d: %d commits", round, commits)
		}
	}
}

func countBoth(a, b map[int]bool) int {
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}
