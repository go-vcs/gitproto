package odb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// spoil overwrites the compressed bytes of entry i of the installed pack at
// path, and leaves its header: from then on the entry can be walked through, and
// not inflated.
func spoil(t *testing.T, path string, p *pb, i int) {
	t.Helper()
	h, err := parseEntryHeader(p.buf.Bytes()[p.offs[i]:])
	if err != nil {
		t.Fatal(err)
	}
	end := int64(p.buf.Len())
	if i+1 < len(p.offs) {
		end = p.offs[i+1]
	}
	from := p.offs[i] + int64(h.n)
	f, err := os.OpenFile(path+".pack", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(make([]byte, end-from), from); err != nil {
		t.Fatal(err)
	}
}

// entries is how many bases s holds, and the bytes they count for.
func (c *baseCache) entries() (n int, held int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.at), c.held
}

// A walk returns every entry from the object asked for down to the one that is
// not a delta, that one included; for an object stored whole it is the only one.
// It comes before the tests that read objects: they index the chain a walk
// returns, and would panic on a wrong one before this test could name the fault.
func TestWalkEndsAtTheBase(t *testing.T) {
	dir := newObjects(t)
	p, _ := chainPack(3)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	pk := s.packs.Load().list[0]
	for from := 0; from <= 3; from++ {
		c, err := s.walk(context.Background(), &lease{}, pk, p.offs[from], nil)
		if err != nil {
			t.Fatalf("from object %d: %v", from, err)
		}
		if len(c.steps) != from+1 {
			t.Fatalf("from object %d: %d entries, want %d", from, len(c.steps), from+1)
		}
		for i, st := range c.steps {
			if st.p != pk || st.off != p.offs[from-i] {
				t.Errorf("from object %d: entry %d is at %d, want %d", from, i, st.off, p.offs[from-i])
			}
			delta := st.h.kind == kindOfsDelta || st.h.kind == kindRefDelta
			if last := i == from; delta == last {
				t.Errorf("from object %d: entry %d has kind %d", from, i, st.h.kind)
			}
		}
		if c.baseLoose || c.hit != nil {
			t.Errorf("from object %d: loose base %v, cached base %v", from, c.baseLoose, c.hit != nil)
		}
	}
}

// The last object of a chain, read again from the cached base just below it, has
// the content and the type of the chain, not those of its own delta entry.
func TestDeltaCacheHitAboveTheBase(t *testing.T) {
	dir := newObjects(t)
	p, contents := chainPack(5)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	for round := 0; round < 2; round++ {
		got, err := readBlob(t, s, p.ids[5], 1000)
		if err != nil || !bytes.Equal(got, contents[5]) {
			t.Errorf("round %d: read %q, %v, want %q", round, got, err, contents[5])
		}
		typ, _, err := s.Type(context.Background(), p.ids[5])
		if err != nil || typ != packfile.Blob {
			t.Errorf("round %d: type %v, %v, want a blob", round, typ, err)
		}
	}
}

// A chain read once is not inflated down to its base again: the second read
// succeeds although nothing below the last delta can be inflated any more.
func TestDeltaCacheSparesTheChain(t *testing.T) {
	for _, off := range []bool{false, true} {
		dir := newObjects(t)
		p, contents := chainPack(5)
		p.install(t, dir)
		s := mustOpen(t, dir, Limits{NoDeltaCache: off})
		if _, err := readBlob(t, s, p.ids[5], 1000); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			spoil(t, lastPack, p, i)
		}
		for i := 5; i >= 0; i-- {
			got, err := readBlob(t, s, p.ids[i], 1000)
			if off {
				if err == nil {
					t.Errorf("object %d read from a spoiled pack without a cache", i)
				}
			} else if err != nil || !bytes.Equal(got, contents[i]) {
				t.Errorf("object %d: %v", i, err)
			}
		}
		// the object asked for is not a base, and is not kept
		spoil(t, lastPack, p, 5)
		if _, err := readBlob(t, s, p.ids[5], 1000); err == nil {
			t.Error("the last object of the chain was cached")
		}
	}
}

// Nor is it walked down to its base again: the second read, and the type,
// succeed although no header below the last delta can be read any more.
func TestDeltaCacheStopsTheWalk(t *testing.T) {
	ctx := context.Background()
	for _, off := range []bool{false, true} {
		dir := newObjects(t)
		p, contents := chainPack(5)
		p.install(t, dir)
		s := mustOpen(t, dir, Limits{NoDeltaCache: off})
		if _, err := readBlob(t, s, p.ids[5], 1000); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(lastPack+".pack", os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			if _, err := f.WriteAt([]byte{0}, p.offs[i]); err != nil { // kind 0 is no kind
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		for i := 5; i >= 0; i-- {
			got, err := readBlob(t, s, p.ids[i], 1000)
			typ, _, terr := s.Type(ctx, p.ids[i])
			if off {
				if err == nil || terr == nil {
					t.Errorf("object %d without a cache, below a spoiled header: read %v, type %v", i, err, terr)
				}
				continue
			}
			if err != nil || !bytes.Equal(got, contents[i]) {
				t.Errorf("object %d: %v", i, err)
			}
			if terr != nil || typ != packfile.Blob {
				t.Errorf("type of object %d: %v, %v", i, typ, terr)
			}
		}
	}
}

// MaxDeltaDepth counts the entries below a cached base: it refuses the same
// objects, whatever was read before.
func TestDeltaCacheHitCountsForTheDepth(t *testing.T) {
	ctx := context.Background()
	const k = 20
	dir := newObjects(t)
	p, _ := chainPack(k)
	p.install(t, dir)
	for _, depth := range []int{k - 2, k - 1, k} {
		s := mustOpen(t, dir, Limits{MaxDeltaDepth: depth})
		for round := 0; round < 2; round++ {
			for i, id := range p.ids { // upwards: each finds the bases below it
				_, err := readBlob(t, s, id, 1000)
				_, _, terr := s.Type(ctx, id)
				if i <= depth && (err != nil || terr != nil) {
					t.Errorf("depth %d, round %d, object %d: read %v, type %v", depth, round, i, err, terr)
				}
				if i > depth && (!errors.Is(err, packfile.ErrLimit) || !errors.Is(terr, packfile.ErrLimit)) {
					t.Errorf("depth %d, round %d, object %d: read %v, type %v, want ErrLimit", depth, round, i, err, terr)
				}
			}
		}
	}
}

// A chain that goes on in another pack does not use what is cached from there:
// its own entries would then be kept, and outlive that pack.
func TestDeltaCacheStaysInThePack(t *testing.T) {
	dir := newObjects(t)
	other, contents := chainPack(3)
	other.install(t, dir)
	x, y := bytes.Repeat([]byte("x"), 50), bytes.Repeat([]byte("y"), 50)
	p := newPB()
	p.ofs(packfile.Blob, p.ref(packfile.Blob, other.ids[1], len(contents[1]), x), len(x), y)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	if _, err := readBlob(t, s, other.ids[3], 1000); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.bases.entries(); n != 3 {
		t.Fatalf("%d bases kept from the other pack, want 3", n)
	}
	if got, err := readBlob(t, s, oid(packfile.Blob, y), 1000); err != nil || !bytes.Equal(got, y) {
		t.Fatal(err)
	}
	if n, _ := s.bases.entries(); n != 3 {
		t.Errorf("%d bases once a chain went through both packs, want 3", n)
	}
}

// A hit is refused by the bounds that refuse a miss, to the byte.
func TestDeltaCacheHitIsCharged(t *testing.T) {
	const k = 5
	dir := newObjects(t)
	p, contents := chainPack(k)
	p.install(t, dir)
	inflate, work := make([]int64, k+1), make([]int64, k+1)
	inflate[0] = int64(len(contents[0]))
	for i := 1; i <= k; i++ {
		inflate[i] = inflate[i-1] + int64(len(insertDelta(len(contents[i-1]), contents[i])))
		work[i] = work[i-1] + int64(len(contents[i]))
	}
	for _, tc := range []struct {
		name string
		need []int64
		lim  func(int64) Limits
	}{
		{"MaxInflateBytes", inflate, func(n int64) Limits { return Limits{MaxInflateBytes: n} }},
		{"MaxDeltaWork", work, func(n int64) Limits { return Limits{MaxDeltaWork: n} }},
	} {
		for _, need := range tc.need {
			for _, n := range []int64{need - 1, need} {
				if n <= 0 { // zero is the default
					continue
				}
				s := mustOpen(t, dir, tc.lim(n))
				// Twice, upwards: each read finds what the one before it left.
				for round := 0; round < 2; round++ {
					for i, id := range p.ids {
						_, err := readBlob(t, s, id, 1000)
						if tc.need[i] <= n && err != nil {
							t.Errorf("%s %d, round %d, object %d needs %d: %v", tc.name, n, round, i, tc.need[i], err)
						}
						if tc.need[i] > n && !errors.Is(err, packfile.ErrLimit) {
							t.Errorf("%s %d, round %d, object %d needs %d: %v, want ErrLimit", tc.name, n, round, i, tc.need[i], err)
						}
					}
				}
			}
		}
	}
}

// ReadWithin takes the same from its caller for a hit as for a miss.
func TestDeltaCacheHitIsChargedToTheCaller(t *testing.T) {
	ctx := context.Background()
	dir := newObjects(t)
	p, _ := chainPack(5)
	p.install(t, dir)
	cold := mustOpen(t, dir, Limits{NoDeltaCache: true})
	warm := mustOpen(t, dir, Limits{})
	if _, err := readBlob(t, warm, p.ids[5], 1000); err != nil {
		t.Fatal(err)
	}
	const lots = 1 << 30
	for i, id := range p.ids {
		miss, hit := int64(lots), int64(lots)
		if _, _, err := cold.ReadWithin(ctx, id, 1000, &miss); err != nil {
			t.Fatal(err)
		}
		if _, _, err := warm.ReadWithin(ctx, id, 1000, &hit); err != nil {
			t.Fatal(err)
		}
		if hit != miss {
			t.Errorf("object %d: a hit takes %d, a miss %d", i, lots-hit, lots-miss)
		}
		need := lots - miss
		for less := int64(0); less < need; less++ {
			work := less
			if _, _, err := warm.ReadWithin(ctx, id, 1000, &work); !errors.Is(err, packfile.ErrLimit) || work < 0 {
				t.Fatalf("object %d, within %d of %d: %v, %d left", i, less, need, err, work)
			}
		}
	}
}

// What a call gets from the cache is bounded by its max, and its own to write to.
func TestDeltaCacheObjectIsACopy(t *testing.T) {
	dir := newObjects(t)
	p, contents := chainPack(3)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	if _, err := readBlob(t, s, p.ids[3], 1000); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := readBlob(t, s, p.ids[i], len(contents[i])-1); !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("object %d above max: %v", i, err)
		}
		got, err := readBlob(t, s, p.ids[i], len(contents[i]))
		if err != nil {
			t.Fatal(err)
		}
		clear(got)
	}
	for i, want := range contents {
		if got, err := readBlob(t, s, p.ids[i], 1000); err != nil || !bytes.Equal(got, want) {
			t.Errorf("object %d after a caller wrote to its copies: %v", i, err)
		}
	}
}

// Only a chain that is in one pack is cached.
func TestDeltaCacheOnePackOnly(t *testing.T) {
	dir := newObjects(t)
	a, b, c := bytes.Repeat([]byte("a"), 50), bytes.Repeat([]byte("b"), 50), bytes.Repeat([]byte("c"), 50)
	b1, b2 := append(bytes.Clone(b), '1'), append(bytes.Clone(b), '2')
	c1, c2 := append(bytes.Clone(c), '1'), append(bytes.Clone(c), '2')
	other := newPB()
	other.base(packfile.Blob, b)
	other.install(t, dir)
	writeLoose(t, dir, oid(packfile.Blob, c), looseRaw("blob", c))
	p := newPB()
	p.ofs(packfile.Blob, p.base(packfile.Blob, a), len(a), append(bytes.Clone(a), '1'))
	p.ofs(packfile.Blob, p.ref(packfile.Blob, oid(packfile.Blob, b), len(b), b1), len(b1), b2)
	p.ofs(packfile.Blob, p.ref(packfile.Blob, oid(packfile.Blob, c), len(c), c1), len(c1), c2)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	for _, want := range [][]byte{b2, c2, b2, c2} {
		if got, err := readBlob(t, s, oid(packfile.Blob, want), 1000); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%q: %v", want, err)
		}
	}
	if n, _ := s.bases.entries(); n != 0 {
		t.Errorf("%d bases kept from chains over another pack or a loose object", n)
	}
	if _, err := readBlob(t, s, oid(packfile.Blob, append(bytes.Clone(a), '1')), 1000); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.bases.entries(); n != 1 {
		t.Errorf("%d bases kept from a chain in one pack, want 1", n)
	}
}

// The bases of a pack go away with it, and those of a store with the store.
func TestDeltaCacheFollowsThePack(t *testing.T) {
	dir := newObjects(t)
	p, _ := chainPack(4)
	p.install(t, dir)
	gone := lastPack
	q := newPB()
	x, y := bytes.Repeat([]byte("x"), 60), bytes.Repeat([]byte("y"), 60)
	q.ofs(packfile.Blob, q.base(packfile.Blob, x), len(x), y)
	q.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	for _, id := range []packfile.ID{p.ids[4], q.ids[1]} {
		if _, err := readBlob(t, s, id, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.bases.entries(); n != 5 {
		t.Fatalf("%d bases, want 5", n)
	}
	for _, ext := range []string{".idx", ".pack"} {
		if err := os.Remove(gone + ext); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := readBlob(t, s, oid(packfile.Blob, []byte("nowhere")), 1000); !errors.Is(err, packfile.ErrNotFound) {
		t.Fatal(err)
	}
	if n, held := s.bases.entries(); n != 1 || held != int64(len(x))+baseOverhead {
		t.Errorf("%d bases of %d bytes once the pack is gone, want the other pack's", n, held)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if n, held := s.bases.entries(); n != 0 || held != 0 {
		t.Errorf("%d bases of %d bytes after Close", n, held)
	}
}

// A store with NoDeltaCache has a nil cache, and makes every call on it.
func TestBaseCacheNil(t *testing.T) {
	var c *baseCache
	p := &pack{}
	for name, f := range map[string]func(){
		"find": func() {
			if e, i := c.find([]step{{p: p, off: 1}}); e != nil || i != 0 {
				t.Errorf("found %+v at %d in a nil cache", e, i)
			}
		},
		"keep":   func() { c.keep(step{p: p, off: 1}, packfile.Blob, []byte("x"), made{}) },
		"retire": func() { c.retire([]*pack{p}) },
		"close":  func() { c.close() },
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s on a nil cache: %v", name, r)
				}
			}()
			f()
		}()
	}
}

// Each budget refuses an entry on its own. A store cannot show it for the first
// two: what it holds was made by a call with the same bounds, which paid for it.
func TestBaseCharge(t *testing.T) {
	e := &base{made: made{depth: 2, stored: 30, work: 40}}
	for _, tc := range []struct {
		name               string
		left, work, shared int64
		ok                 bool
	}{
		{"all it needs", 30, 40, 40, true},
		{"inflated bytes", 29, 40, 40, false},
		{"delta work", 30, 39, 40, false},
		{"what the caller has left", 30, 40, 39, false},
	} {
		shared := tc.shared
		b := &budget{left: tc.left, work: tc.work, shared: &shared}
		err := e.charge(b)
		if tc.ok && (err != nil || b.left != 0 || b.work != 0 || shared != 0) {
			t.Errorf("%s: %v, %d, %d and %d left", tc.name, err, b.left, b.work, shared)
		}
		if !tc.ok && !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("one byte short of %s: %v, want ErrLimit", tc.name, err)
		}
	}
}

func TestBaseCacheBounds(t *testing.T) {
	p, q := &pack{}, &pack{}
	at := func(p *pack, off int64) step { return step{p: p, off: off} }
	has := func(c *baseCache, st step) bool { e, _ := c.find([]step{st}); return e != nil }
	data := func(n int) []byte { return make([]byte, n) }

	c := newBaseCache(2 * (100 + baseOverhead))
	c.keep(at(p, 1), packfile.Blob, data(100), made{})
	c.keep(at(p, 2), packfile.Blob, data(100), made{})
	if n, held := c.entries(); n != 2 || held != c.max {
		t.Fatalf("%d entries of %d bytes, want the bound filled by 2", n, held)
	}
	// the entry used last stays, whichever came first
	if !has(c, at(p, 1)) {
		t.Fatal("entry 1 is missing")
	}
	c.keep(at(p, 3), packfile.Blob, data(100), made{})
	if !has(c, at(p, 1)) || has(c, at(p, 2)) || !has(c, at(p, 3)) {
		t.Error("the entry dropped is not the one used longest ago")
	}
	// what is larger than the whole cache drops nothing
	c.keep(at(p, 4), packfile.Blob, data(int(c.max)-baseOverhead+1), made{})
	if n, _ := c.entries(); n != 2 || has(c, at(p, 4)) {
		t.Error("an entry above the bound was kept, or made room for")
	}
	c.keep(at(p, 5), packfile.Blob, data(int(c.max)-baseOverhead), made{})
	if n, held := c.entries(); n != 1 || held != c.max {
		t.Errorf("%d entries of %d bytes, want the one that fills the bound", n, held)
	}
	// an entry kept twice counts once
	c.keep(at(p, 5), packfile.Blob, data(int(c.max)-baseOverhead), made{})
	if n, held := c.entries(); n != 1 || held != c.max {
		t.Errorf("%d entries of %d bytes after a second keep", n, held)
	}

	// the nearest entry, and its place
	c = newBaseCache(1 << 20)
	c.keep(at(p, 1), packfile.Blob, data(1), made{})
	c.keep(at(p, 3), packfile.Blob, data(3), made{})
	if e, i := c.find([]step{at(p, 5), at(p, 4), at(p, 3), at(p, 2), at(p, 1)}); e == nil || i != 2 || len(e.data) != 3 {
		t.Errorf("found %+v at %d", e, i)
	}

	// two packs let go of at once, then calls that were still reading them
	r := &pack{}
	c.keep(at(q, 1), packfile.Blob, data(1), made{})
	c.keep(at(r, 1), packfile.Blob, data(1), made{})
	c.retire([]*pack{p, r})
	c.keep(at(p, 1), packfile.Blob, data(1), made{})
	c.keep(at(r, 2), packfile.Blob, data(1), made{})
	if n, held := c.entries(); n != 1 || held != 1+baseOverhead || !has(c, at(q, 1)) {
		t.Errorf("%d entries of %d bytes after two of three packs are gone", n, held)
	}
	c.close()
	c.keep(at(q, 1), packfile.Blob, data(1), made{})
	if n, held := c.entries(); n != 0 || held != 0 {
		t.Errorf("%d entries of %d bytes after close", n, held)
	}
}

// Dropping many packs goes over the cache once: the time must not grow with
// packs times entries.
func BenchmarkBaseCacheRetire(b *testing.B) {
	const entries = 100_000
	for _, packs := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("packs=%d", packs), func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				kept, gone := &pack{}, make([]*pack, packs)
				c := newBaseCache(1 << 30)
				for i := range int64(entries) {
					c.keep(step{p: kept, off: i}, packfile.Blob, nil, made{})
				}
				for i := range gone {
					gone[i] = &pack{}
					c.keep(step{p: gone[i], off: 1}, packfile.Blob, nil, made{})
				}
				b.StartTimer()
				c.retire(gone)
			}
		})
	}
}

func TestDeltaCacheLimits(t *testing.T) {
	if _, err := Open(newObjects(t), Limits{DeltaCacheBytes: -1}); err == nil {
		t.Error("a negative DeltaCacheBytes is accepted")
	}
	if s := mustOpen(t, newObjects(t), Limits{}); s.bases.max != 96<<20 {
		t.Errorf("default bound is %d", s.bases.max)
	}
	if s := mustOpen(t, newObjects(t), Limits{NoDeltaCache: true, DeltaCacheBytes: 1 << 20}); s.bases != nil {
		t.Error("NoDeltaCache leaves a cache")
	}
	// A cache of two bases under a chain of 20 changes no answer.
	dir := newObjects(t)
	p, contents := chainPack(20)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{DeltaCacheBytes: 1200})
	for _, i := range []int{20, 3, 19, 0, 20, 10, 9, 11, 1} {
		if got, err := readBlob(t, s, p.ids[i], 1000); err != nil || !bytes.Equal(got, contents[i]) {
			t.Errorf("object %d: %v", i, err)
		}
		if _, held := s.bases.entries(); held > 1200 {
			t.Errorf("%d bytes held", held)
		}
	}
}

// Calls share the cache while packs come and go under them.
func TestDeltaCacheConcurrent(t *testing.T) {
	dir := newObjects(t)
	p, contents := chainPack(12)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{DeltaCacheBytes: 3000})
	ctx := context.Background()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := g; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				i := n * 5 % len(contents)
				_, got, err := s.Read(ctx, p.ids[i], 1000)
				if err != nil || !bytes.Equal(got, contents[i]) {
					t.Errorf("object %d: %v", i, err)
					return
				}
				clear(got)
			}
		}()
	}
	// The same objects in a new pack, then the old one gone, as gc does.
	for n := 0; n < 20; n++ {
		old := lastPack
		p.install(t, dir)
		if _, _, err := s.Read(ctx, oid(packfile.Blob, []byte("nowhere")), 1000); !errors.Is(err, packfile.ErrNotFound) {
			t.Error(err)
		}
		for _, ext := range []string{".idx", ".pack"} {
			if err := os.Remove(old + ext); err != nil {
				t.Error(err)
			}
		}
		if _, _, err := s.Read(ctx, oid(packfile.Blob, []byte("nowhere")), 1000); !errors.Is(err, packfile.ErrNotFound) {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
	s.mu.Lock()
	live := map[*pack]bool{}
	for _, k := range s.known {
		live[k] = true
	}
	s.mu.Unlock()
	for k := range s.bases.at {
		if !live[k.p] {
			t.Error("the cache holds a base of a pack that is gone")
		}
	}
}
