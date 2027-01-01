package odb

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"hash"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func TestEntryHeader(t *testing.T) {
	for _, sz := range []uint64{0, 1, 15, 16, 127, 2047, 2048, 1 << 20, 1<<32 + 5, 1<<59 + 3} {
		for _, k := range []int{1, 2, 3, 4} {
			h, err := parseEntryHeader(encHeader(k, sz))
			if err != nil || h.kind != k || h.size != sz || h.n != len(encHeader(k, sz)) {
				t.Fatalf("kind %d size %d: %+v %v", k, sz, h, err)
			}
		}
	}
	for _, rel := range []uint64{1, 127, 128, 129, 16511, 16512, 1 << 20, 1<<40 + 7, 1<<55 + 9} {
		b := append(encHeader(6, 10), encOfs(rel)...)
		h, err := parseEntryHeader(b)
		if err != nil || h.kind != 6 || h.rel != rel || h.n != len(b) {
			t.Fatalf("rel %d: %+v %v", rel, h, err)
		}
	}
	var base packfile.ID
	base[0], base[19] = 7, 9
	b := append(encHeader(7, 10), base[:]...)
	if h, err := parseEntryHeader(b); err != nil || h.base != base || h.n != len(b) {
		t.Fatalf("ref: %+v %v", h, err)
	}
	bad := map[string][]byte{
		"empty":          nil,
		"type 0":         {0x05},
		"type 5":         {0x55},
		"truncated size": {0xb5},
		"size overflows": append(append([]byte{0xbf}, bytes.Repeat([]byte{0xff}, 8)...), 0x7f),
		"size shift 64":  append(append([]byte{0xbf}, bytes.Repeat([]byte{0xff}, 9)...), 0x01),
		"ofs missing":    {0x65},
		"ofs truncated":  {0x65, 0x81},
		"ofs overflow":   append([]byte{0x65}, bytes.Repeat([]byte{0xff}, 12)...),
		"ref truncated":  append([]byte{0x75}, make([]byte, 19)...),
		"ref missing":    {0x75},
	}
	for name, b := range bad {
		if _, err := parseEntryHeader(b); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// the longest size varint allowed: 8 bytes
	if h, err := parseEntryHeader(append(append([]byte{0xbf}, bytes.Repeat([]byte{0xff}, 8)...), 0x0f)); err != nil || h.size != 1<<64-1 {
		t.Errorf("largest size refused: %+v %v", h, err)
	}
}

func readBlob(t *testing.T, s *Store, id packfile.ID, max int) ([]byte, error) {
	t.Helper()
	_, d, err := s.Read(context.Background(), id, max)
	return d, err
}

// chainPack builds base + k OFS deltas, each a variation of the previous.
func chainPack(k int) (*pb, [][]byte) {
	p := newPB()
	cur := bytes.Repeat([]byte("base content "), 20)
	contents := [][]byte{cur}
	off := p.base(packfile.Blob, cur)
	for i := 0; i < k; i++ {
		next := append(append([]byte(nil), cur...), byte('a'+i%26))
		off = p.ofs(packfile.Blob, off, len(cur), next)
		cur = next
		contents = append(contents, cur)
	}
	return p, contents
}

func TestCraftedChains(t *testing.T) {
	dir := newObjects(t)
	p, contents := chainPack(20)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	for i, c := range contents {
		got, err := readBlob(t, s, p.ids[i], 1<<20)
		if err != nil || !bytes.Equal(got, c) {
			t.Fatalf("object %d: %v", i, err)
		}
		ty, ok, err := s.Type(context.Background(), p.ids[i])
		if ty != packfile.Blob || !ok || err != nil {
			t.Fatalf("Type %d: %v %v %v", i, ty, ok, err)
		}
	}
	// depth: k deltas pass with MaxDeltaDepth == k and fail with k-1
	last := p.ids[20]
	if _, err := readBlob(t, mustOpen(t, dir, Limits{MaxDeltaDepth: 20}), last, 1<<20); err != nil {
		t.Fatalf("depth 20 of 20: %v", err)
	}
	for _, f := range []func(*Store) error{
		func(s *Store) error { _, err := readBlob(t, s, last, 1<<20); return err },
		func(s *Store) error { _, _, err := s.Type(context.Background(), last); return err },
	} {
		if err := f(mustOpen(t, dir, Limits{MaxDeltaDepth: 19})); !errors.Is(err, packfile.ErrLimit) {
			t.Fatalf("depth 20 of 19: %v", err)
		}
	}
	// a result above max (the last step) and above MaxObjectBytes (an intermediate)
	if _, err := readBlob(t, s, last, len(contents[20])-1); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("delta result above max: %v", err)
	}
	if _, err := readBlob(t, mustOpen(t, dir, Limits{MaxObjectBytes: len(contents[0]) + 3}), last, 1<<20); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("intermediate above MaxObjectBytes: %v", err)
	}
	// the budget of a call is over the whole chain
	if _, err := readBlob(t, mustOpen(t, dir, Limits{MaxInflateBytes: 3000}), last, 1<<20); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("budget: %v", err)
	}
	// and a base alone fits where the chain does not
	if _, err := readBlob(t, mustOpen(t, dir, Limits{MaxInflateBytes: 3000}), p.ids[0], 1<<20); err != nil {
		t.Fatalf("base within budget: %v", err)
	}
}

func TestCraftedRefDeltas(t *testing.T) {
	dir := newObjects(t)
	p := newPB()
	a := []byte(strings.Repeat("a", 50))
	b := []byte(strings.Repeat("a", 49) + "b")
	c := []byte(strings.Repeat("c", 60))
	p.base(packfile.Blob, a)
	p.ref(packfile.Blob, oid(packfile.Blob, a), len(a), b)
	// a delta whose base is a loose object
	writeLoose(t, dir, oid(packfile.Blob, c), looseRaw("blob", c))
	c2 := append(append([]byte(nil), c...), '!')
	p.ref(packfile.Blob, oid(packfile.Blob, c), len(c), c2)
	// a delta whose base is nowhere
	ghost := oid(packfile.Blob, []byte("ghost"))
	d := []byte("ghost!")
	p.ref(packfile.Blob, ghost, 5, d)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	for _, w := range [][]byte{a, b, c2} {
		if got, err := readBlob(t, s, oid(packfile.Blob, w), 1000); err != nil || !bytes.Equal(got, w) {
			t.Fatalf("%q: %v", w, err)
		}
	}
	if ty, ok, err := s.Type(context.Background(), oid(packfile.Blob, c2)); ty != packfile.Blob || !ok || err != nil {
		t.Fatalf("Type over loose base: %v %v %v", ty, ok, err)
	}
	if _, err := readBlob(t, s, oid(packfile.Blob, d), 1000); !errors.Is(err, packfile.ErrMissingBase) {
		t.Fatalf("missing base: %v", err)
	}
	if _, _, err := s.Type(context.Background(), oid(packfile.Blob, d)); !errors.Is(err, packfile.ErrMissingBase) {
		t.Fatalf("Type, missing base: %v", err)
	}
	// a REF_DELTA base that is a corrupt loose object
	bad := oid(packfile.Blob, []byte("bad"))
	writeLoose(t, dir, bad, looseRaw("blob", []byte("not bad")))
	dir2 := newObjects(t)
	writeLoose(t, dir2, bad, looseRaw("blob", []byte("not bad")))
	q := newPB()
	q.ref(packfile.Blob, bad, 3, []byte("bad!"))
	q.install(t, dir2)
	if _, err := readBlob(t, mustOpen(t, dir2, Limits{}), oid(packfile.Blob, []byte("bad!")), 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("corrupt loose base: %v", err)
	}
}

// ReadWithin charges a delta chain to its caller, to the byte, and nothing else.
func TestReadWithin(t *testing.T) {
	ctx := context.Background()
	dir := newObjects(t)
	// Sizes far apart: where one charge is larger than all that follow, or
	// smaller, no later charge refuses in its place.
	sizes := []int{400, 200, 100, 90, 400, 50, 10, 20}
	v := func(i int) []byte { return []byte(strings.Repeat(string(rune('a'+i)), sizes[i])) }
	id := func(i int) packfile.ID { return oid(packfile.Blob, v(i)) }
	link := func(from, to int) int64 { return int64(len(insertDelta(len(v(from)), v(to))) + len(v(to)) + LinkWork) }
	p := newPB()
	zero := p.base(packfile.Blob, v(0))
	one := p.ofs(packfile.Blob, zero, len(v(0)), v(1))
	p.ofs(packfile.Blob, one, len(v(1)), v(2))
	p.ref(packfile.Blob, id(0), len(v(0)), v(3))
	writeLoose(t, dir, id(4), looseRaw("blob", v(4)))
	p.ref(packfile.Blob, id(4), len(v(4)), v(5))
	six := p.base(packfile.Blob, v(6))
	p.ofs(packfile.Blob, six, len(v(6)), v(7))
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	cold := mustOpen(t, dir, Limits{NoDeltaCache: true})
	for _, tc := range []struct {
		name string
		obj  int
		work int64
	}{
		{"stored whole", 0, 0},
		{"loose", 4, 0},
		{"one OFS_DELTA", 1, 400 + link(0, 1)},
		{"two OFS_DELTA", 2, 400 + link(0, 1) + link(1, 2)},
		{"a REF_DELTA", 3, 400 + link(0, 3)},
		{"a REF_DELTA over a loose object", 5, 400 + link(4, 5)},
		{"smaller than a link", 7, 10 + link(6, 7)},
	} {
		work := tc.work
		if _, got, err := s.ReadWithin(ctx, id(tc.obj), 1000, &work); err != nil || !bytes.Equal(got, v(tc.obj)) || work != 0 {
			t.Errorf("%s, within %d: %v, %d left", tc.name, tc.work, err, work)
		}
		if _, got, err := s.ReadWithin(ctx, id(tc.obj), 1000, nil); err != nil || !bytes.Equal(got, v(tc.obj)) {
			t.Errorf("%s, no bound: %v", tc.name, err)
		}
		// Every step of the count refuses: from the bases the reads above left
		// in the cache, and from the pack, which charges in another place.
		for _, from := range []struct {
			name string
			s    *Store
		}{{"cached", s}, {"no cache", cold}} {
			for less := int64(0); less < tc.work; less++ {
				work := less
				if _, got, err := from.s.ReadWithin(ctx, id(tc.obj), 1000, &work); !errors.Is(err, packfile.ErrLimit) || got != nil || work < 0 {
					t.Fatalf("%s, %s, within %d of %d: %v, %d left", tc.name, from.name, less, tc.work, err, work)
				}
			}
		}
	}
	// the calls share what is left
	work := 2*(400+link(0, 1)) - 1
	if _, _, err := s.ReadWithin(ctx, id(1), 1000, &work); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadWithin(ctx, id(1), 1000, &work); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("the second call: %v", err)
	}
}

// A size that does not fit an int64 is over any bound, and is not taken off it.
func TestTakeShared(t *testing.T) {
	for _, tc := range []struct {
		n    uint64
		ok   bool
		left int64
	}{
		{math.MaxInt64, true, 0},
		{math.MaxInt64 + 1, false, math.MaxInt64},
		{math.MaxUint64, false, math.MaxInt64},
	} {
		left := int64(math.MaxInt64)
		err := (&budget{shared: &left}).takeShared(tc.n)
		if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, packfile.ErrLimit) || left != tc.left {
			t.Errorf("%d: %v, %d left", tc.n, err, left)
		}
	}
	// a call that names no shared budget is not bounded by one
	if err := (&budget{}).takeShared(math.MaxUint64); err != nil {
		t.Errorf("no shared budget: %v", err)
	}
}

func TestCraftedCycles(t *testing.T) {
	// A -> B -> A, and a self-reference, through REF_DELTA
	dir := newObjects(t)
	idA, idB, idC := packfile.ID{0x11}, packfile.ID{0x22}, packfile.ID{0x33}
	p := newPB()
	d := insertDelta(3, []byte("abc"))
	p.add(idA, encHeader(7, uint64(len(d))), idB[:], zbytes(d))
	p.add(idB, encHeader(7, uint64(len(d))), idA[:], zbytes(d))
	p.add(idC, encHeader(7, uint64(len(d))), idC[:], zbytes(d))
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	for _, id := range []packfile.ID{idA, idB, idC} {
		if _, err := readBlob(t, s, id, 100); !errors.Is(err, packfile.ErrCorrupt) {
			t.Fatalf("cycle %x: %v", id[0], err)
		}
		if _, _, err := s.Type(context.Background(), id); !errors.Is(err, packfile.ErrCorrupt) {
			t.Fatalf("Type cycle %x: %v", id[0], err)
		}
	}
	// a ring of 40: the visited map path
	dir2 := newObjects(t)
	var ids []packfile.ID
	for i := 0; i < 40; i++ {
		ids = append(ids, packfile.ID{0x40, byte(i)})
	}
	r := newPB()
	for i, id := range ids {
		r.add(id, encHeader(7, uint64(len(d))), ids[(i+1)%40][:], zbytes(d))
	}
	r.install(t, dir2)
	if _, err := readBlob(t, mustOpen(t, dir2, Limits{}), ids[0], 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("ring: %v", err)
	}
	// a long REF chain that is not a cycle
	dir3 := newObjects(t)
	l := newPB()
	cur := []byte("start")
	l.base(packfile.Blob, cur)
	for i := 0; i < 40; i++ {
		next := append(append([]byte(nil), cur...), 'x')
		l.ref(packfile.Blob, oid(packfile.Blob, cur), len(cur), next)
		cur = next
	}
	l.install(t, dir3)
	if got, err := readBlob(t, mustOpen(t, dir3, Limits{}), oid(packfile.Blob, cur), 100); err != nil || !bytes.Equal(got, cur) {
		t.Fatalf("long ref chain: %v", err)
	}
}

func TestCraftedBadEntries(t *testing.T) {
	d := insertDelta(3, []byte("abc"))
	mk := func(f func(p *pb, id packfile.ID)) (*Store, packfile.ID) {
		dir := newObjects(t)
		id := packfile.ID{0x77}
		p := newPB()
		f(p, id)
		p.install(t, dir)
		return mustOpen(t, dir, Limits{}), id
	}
	cases := []struct {
		name string
		f    func(p *pb, id packfile.ID)
		want error
	}{
		{"OFS rel 0", func(p *pb, id packfile.ID) {
			p.add(id, encHeader(6, uint64(len(d))), []byte{0}, zbytes(d))
		}, packfile.ErrCorrupt},
		{"OFS before the first entry", func(p *pb, id packfile.ID) {
			p.add(id, encHeader(6, uint64(len(d))), encOfs(13), zbytes(d))
		}, packfile.ErrCorrupt},
		{"invalid type 5", func(p *pb, id packfile.ID) { p.add(id, encHeader(5, 3), zbytes([]byte("abc"))) }, packfile.ErrCorrupt},
		{"declares 1 TiB", func(p *pb, id packfile.ID) { p.add(id, encHeader(3, 1<<40), zbytes([]byte("abc"))) }, packfile.ErrLimit},
		{"declares more than MaxObjectBytes", func(p *pb, id packfile.ID) { p.add(id, encHeader(3, 1<<27), zbytes([]byte("abc"))) }, packfile.ErrLimit},
		{"declares more than it holds", func(p *pb, id packfile.ID) { p.add(id, encHeader(3, 100), zbytes([]byte("abc"))) }, packfile.ErrCorrupt},
		{"holds more than it declares", func(p *pb, id packfile.ID) { p.add(id, encHeader(3, 2), zbytes([]byte("abc"))) }, packfile.ErrCorrupt},
		{"not zlib", func(p *pb, id packfile.ID) { p.add(id, encHeader(3, 3), []byte("abcdefgh")) }, packfile.ErrCorrupt},
		{"truncated zlib", func(p *pb, id packfile.ID) {
			z := zbytes([]byte("abcabcabc"))
			p.add(id, encHeader(3, 9), z[:len(z)-5])
		}, packfile.ErrCorrupt},
		{"delta base size wrong", func(p *pb, id packfile.ID) {
			base := p.base(packfile.Blob, []byte("abcd"))
			bad := insertDelta(9, []byte("xyz"))
			off := int64(p.buf.Len())
			p.add(id, encHeader(6, uint64(len(bad))), encOfs(uint64(off-base)), zbytes(bad))
		}, packfile.ErrCorrupt},
		{"delta payload huge", func(p *pb, id packfile.ID) {
			base := p.base(packfile.Blob, []byte("abcd"))
			off := int64(p.buf.Len())
			p.add(id, encHeader(6, 1<<40), encOfs(uint64(off-base)), zbytes(d))
		}, packfile.ErrLimit},
		{"entry past the pack", func(p *pb, id packfile.ID) { p.add(id, []byte{0x35}) }, nil},
	}
	for _, c := range cases {
		s, id := mk(c.f)
		_, err := readBlob(t, s, id, 1<<20)
		if c.want == nil {
			if err == nil {
				t.Errorf("%s: accepted", c.name)
			}
			continue
		}
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	// Type needs only the header: a body that cannot inflate does not hide the type
	s, id := mk(func(p *pb, id packfile.ID) { p.add(id, encHeader(2, 100), []byte("garbage")) })
	if ty, ok, err := s.Type(context.Background(), id); ty != packfile.Tree || !ok || err != nil {
		t.Fatalf("Type from the header: %v %v %v", ty, ok, err)
	}
	if _, err := readBlob(t, s, id, 1000); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("Read of the same: %v", err)
	}
}

func TestPackZlibBomb(t *testing.T) {
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	dir := newObjects(t)
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	zeros := make([]byte, 1<<20)
	for i := 0; i < 64; i++ {
		w.Write(zeros)
	}
	w.Close()
	p := newPB()
	id := packfile.ID{0x99}
	p.add(id, encHeader(3, 100), buf.Bytes())
	p.install(t, dir)
	if _, err := readBlob(t, mustOpen(t, dir, Limits{}), id, 1<<30); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("bomb: %v", err)
	}
}

func TestVerifyPackedDetectsSubstitution(t *testing.T) {
	dir := newObjects(t)
	p := newPB()
	id := oid(packfile.Blob, []byte("what the name says"))
	p.add(id, encHeader(3, 4), zbytes([]byte("evil")))
	p.install(t, dir)
	if got, err := readBlob(t, mustOpen(t, dir, Limits{TrustPackIndex: true}), id, 100); err != nil || string(got) != "evil" {
		t.Fatalf("unverified: %q %v", got, err)
	}
	if _, err := readBlob(t, mustOpen(t, dir, Limits{}), id, 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("verified: %v", err)
	}
	// a collision-flagged packed object is refused too
	old := newSHA1
	defer func() { newSHA1 = old }()
	q := newPB()
	q.base(packfile.Blob, []byte("good"))
	dir2 := newObjects(t)
	q.install(t, dir2)
	newSHA1 = func() hash.Hash { return fakeCollision{old()} }
	if _, err := readBlob(t, mustOpen(t, dir2, Limits{}), q.ids[0], 100); !errors.Is(err, packfile.ErrCollision) {
		t.Fatalf("collision: %v", err)
	}
}

func TestOpenRefusals(t *testing.T) {
	good := func() (*pb, []byte, []byte) {
		p := newPB()
		p.base(packfile.Blob, []byte("one"))
		pk := p.bytes()
		return p, pk, buildIdx(p.ids, p.offs, pk[len(pk)-20:])
	}
	_, pk, ix := good()
	try := func(name string, pk, ix []byte, l Limits, want error) {
		t.Helper()
		dir := newObjects(t)
		installRaw(t, dir, pk, ix)
		s, err := Open(dir, l)
		if s != nil {
			s.Close()
		}
		if want == nil {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			return
		}
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	mutPk := func(f func(b []byte)) []byte { b := append([]byte(nil), pk...); f(b); return b }
	try("good", pk, ix, Limits{}, nil)
	try("magic", mutPk(func(b []byte) { b[0] = 'X' }), ix, Limits{}, packfile.ErrCorrupt)
	try("version 4", mutPk(func(b []byte) { b[7] = 4 }), ix, Limits{}, packfile.ErrCorrupt)
	try("version 3 is read", mutPk(func(b []byte) { b[7] = 3 }), ix, Limits{}, nil)
	try("version high bytes", mutPk(func(b []byte) { b[4] = 1 }), ix, Limits{}, packfile.ErrCorrupt)
	try("count", mutPk(func(b []byte) { b[11] = 2 }), ix, Limits{}, packfile.ErrCorrupt)
	try("trailer", mutPk(func(b []byte) { b[len(b)-1] ^= 1 }), ix, Limits{}, packfile.ErrCorrupt)
	try("tiny pack", pk[:20], ix, Limits{}, packfile.ErrCorrupt)
	try("idx v1", pk, mutPkIdx(ix, func(b []byte) { b[0] = 0 }), Limits{}, ErrUnsupported)
	try("idx too large", pk, ix, Limits{MaxIdxBytes: 100}, packfile.ErrLimit)
	try("idx offset outside", pk, mutPkIdx(ix, func(b []byte) { put32(b, 8+1024+24, 9999) }), Limits{}, packfile.ErrCorrupt)

	// 2 GiB is not an int on a 32-bit target; there the field cannot hold it
	if big := int64(1) << 31; int64(int(big)) == big {
		if _, err := Open(newObjects(t), Limits{MaxObjectBytes: int(big)}); err == nil {
			t.Error("MaxObjectBytes 2 GiB accepted")
		}
	}
	for _, l := range []Limits{{MaxObjectBytes: -1}, {MaxInflateBytes: -1}, {MaxDeltaDepth: -1}, {MaxIdxBytes: -1}, {MaxPacks: -1}} {
		if _, err := Open(newObjects(t), l); err == nil {
			t.Errorf("%+v accepted", l)
		}
	}
	if _, err := Open(filepath.Join(t.TempDir(), "absent"), Limits{}); err == nil {
		t.Error("absent dir")
	}
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o644)
	if _, err := Open(f, Limits{}); err == nil {
		t.Error("file as dir")
	}

	// MaxPacks
	dir := newObjects(t)
	for i := 0; i < 3; i++ {
		p := newPB()
		p.base(packfile.Blob, []byte{byte(i)})
		p.install(t, dir)
	}
	if _, err := Open(dir, Limits{MaxPacks: 2}); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("MaxPacks: %v", err)
	}
	if s, err := Open(dir, Limits{MaxPacks: 3}); err != nil {
		t.Errorf("MaxPacks at the count: %v", err)
	} else {
		s.Close()
	}

	// an idx without its pack is ignored (git installs the pack first)
	dir = newObjects(t)
	os.WriteFile(filepath.Join(dir, "pack", "pack-lone.idx"), ix, 0o644)
	os.WriteFile(filepath.Join(dir, "pack", "readme"), nil, 0o644)
	os.Mkdir(filepath.Join(dir, "pack", "pack-dir.idx"), 0o755)
	s, err := Open(dir, Limits{})
	if err != nil {
		t.Fatalf("lone idx: %v", err)
	}
	s.Close()
}

func mutPkIdx(ix []byte, f func(b []byte)) []byte {
	b := append([]byte(nil), ix...)
	f(b)
	return b
}

func TestRescan(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	p := newPB()
	p.base(packfile.Blob, []byte("late"))
	id := p.ids[0]
	// a pack installed after Open is found on a miss, by Read and by Type
	if _, ok, _ := s.Type(context.Background(), id); ok {
		t.Fatal("present before it exists")
	}
	p.install(t, dir)
	if ty, ok, err := s.Type(context.Background(), id); ty != packfile.Blob || !ok || err != nil {
		t.Fatalf("Type after install: %v %v %v", ty, ok, err)
	}
	q := newPB()
	q.base(packfile.Blob, []byte("later"))
	q.install(t, dir)
	if got, err := readBlob(t, s, q.ids[0], 100); err != nil || string(got) != "later" {
		t.Fatalf("Read after install: %q %v", got, err)
	}
	// a malformed pack that appears makes a miss an ERROR, not "absent"
	installRaw(t, dir, []byte("garbage that is a pack"), []byte("garbage"))
	absent := packfile.ID{0xee}
	if _, err := readBlob(t, s, absent, 100); errors.Is(err, packfile.ErrNotFound) || err == nil {
		t.Fatalf("miss with a bad pack present: %v", err)
	}
	if _, _, err := s.Type(context.Background(), absent); err == nil {
		t.Fatal("Type miss with a bad pack present")
	}
	// packs already read keep answering
	if _, err := readBlob(t, s, id, 100); err != nil {
		t.Fatalf("known pack: %v", err)
	}
}

func TestContextCancelled(t *testing.T) {
	dir := newObjects(t)
	p, _ := chainPack(5)
	p.install(t, dir)
	body := []byte("loose")
	lid := oid(packfile.Blob, body)
	writeLoose(t, dir, lid, looseRaw("blob", body))
	s := mustOpen(t, dir, Limits{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, id := range []packfile.ID{p.ids[5], lid, {0xab}} {
		if _, _, err := s.Read(ctx, id, 1000); !errors.Is(err, context.Canceled) {
			t.Errorf("Read: %v", err)
		}
		if _, _, err := s.Type(ctx, id); !errors.Is(err, context.Canceled) {
			t.Errorf("Type: %v", err)
		}
	}
	pk := s.packs.Load().list[0]
	i, _ := pk.idx.lookup(p.ids[5])
	if _, err := s.walk(ctx, &lease{}, pk, pk.idx.offset(i), nil); !errors.Is(err, context.Canceled) {
		t.Errorf("walk: %v", err)
	}
	if _, _, err := s.readPacked(ctx, &lease{}, pk, pk.idx.offset(i), 1000, &budget{left: 1 << 20, work: 1 << 20}); !errors.Is(err, context.Canceled) {
		t.Errorf("readPacked: %v", err)
	}
	// mid-chain: a context that ends after the base was inflated
	cctx := &countCtx{Context: context.Background(), after: 3}
	if _, _, err := s.readPacked(cctx, &lease{}, pk, pk.idx.offset(i), 1000, &budget{left: 1 << 20, work: 1 << 20}); err == nil {
		t.Error("context ending mid-chain not noticed")
	}
	// readExact on a stream: cancelled before the first read
	in, err := newInflater(context.Background(), bytes.NewReader(zbytes(make([]byte, 100000))))
	if err != nil {
		t.Fatal(err)
	}
	defer in.release()
	if _, err := readExact(ctx, in.zr, nil, 100000); !errors.Is(err, context.Canceled) {
		t.Errorf("readExact: %v", err)
	}
}

// countCtx reports cancellation from its after-th Err call on.
type countCtx struct {
	context.Context
	after, n int
}

func (c *countCtx) Err() error {
	c.n++
	if c.n > c.after {
		return context.Canceled
	}
	return nil
}

func TestFormatChecks(t *testing.T) {
	// alternates
	dir := newObjects(t)
	os.MkdirAll(filepath.Join(dir, "info"), 0o755)
	alt := filepath.Join(dir, "info", "alternates")
	os.WriteFile(alt, []byte("# only a comment\n\n"), 0o644)
	if s, err := Open(dir, Limits{}); err != nil {
		t.Fatalf("comment-only alternates: %v", err)
	} else {
		s.Close()
	}
	os.WriteFile(alt, []byte("# c\n"+filepath.Join(dir, "info")+"\n"), 0o644)
	if _, err := Open(dir, Limits{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("alternates: %v", err)
	}
	// git skips an entry that is not a directory, so there is nothing to read.
	os.WriteFile(alt, []byte("# c\n/some/other/objects\n"), 0o644)
	if s, err := Open(dir, Limits{}); err != nil {
		t.Fatalf("unresolvable alternate: %v", err)
	} else {
		s.Close()
	}
	// ...but blanks before a "#" make a path, not a comment (git: only column 0).
	for _, name := range []string{" #alt", "\t#alt", "  #alt"} {
		if runtime.GOOS == "windows" && strings.Contains(name, "\t") {
			// A control character is not valid in an NTFS name: no such
			// directory can exist there, so no alternate can name it.
			continue
		}
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(alt, []byte(name+"\n"), 0o644)
		if _, err := Open(dir, Limits{}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("alternate %q: %v", name, err)
		}
	}
	os.Remove(alt)
	os.Mkdir(alt, 0o755) // unreadable as a file: an error, not "no alternates"
	if _, err := Open(dir, Limits{}); err == nil {
		t.Fatal("alternates is a directory")
	}
	os.Remove(alt)

	// objectFormat in the config next to the objects dir
	cfg := filepath.Join(filepath.Dir(dir), "config")
	for cfgText, want := range map[string]bool{
		"[core]\n\tbare = false\n":                                  true,
		"[extensions]\n\tobjectformat = sha1\n":                     true,
		"[Extensions]\n\tObjectFormat = SHA1 # comment\n":           true,
		"[extensions]\n\tobjectformat = sha256\n":                   false,
		"[extensions]\nobjectformat = \"sha256\"\n":                 false,
		"[core]\nobjectformat = sha256\n":                           true,
		"[extensions] objectformat = sha256\n":                      false,
		"; c\n[extensions]\n# c\n\tworktreeConfig = true\n[core]\n": true,
		"[extensions\nobjectformat = sha256\n":                      true,
	} {
		os.WriteFile(cfg, []byte(cfgText), 0o644)
		s, err := Open(dir, Limits{})
		if s != nil {
			s.Close()
		}
		if (err == nil) != want {
			t.Errorf("%q: err = %v, want ok = %v", cfgText, err, want)
		}
		if err != nil && !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: %v is not ErrUnsupported", cfgText, err)
		}
	}
	os.WriteFile(cfg, bytes.Repeat([]byte("#"), maxSmallFile+1), 0o644)
	if _, err := Open(dir, Limits{}); !errors.Is(err, packfile.ErrLimit) {
		t.Errorf("huge config: %v", err)
	}
	os.Remove(cfg)
	os.Mkdir(cfg, 0o755)
	if _, err := Open(dir, Limits{}); err == nil {
		t.Error("config is a directory")
	}
}

// An object at an offset above 2 GiB, in a sparse pack, through a real idx with
// a 64-bit offset table.
func TestLargeOffsetPack(t *testing.T) {
	if strconv.IntSize == 32 {
		t.Skip("a 32-bit process cannot open a file above 2 GiB without O_LARGEFILE (EOVERFLOW)")
	}
	dir := newObjects(t)
	content := []byte("an object far into the pack")
	id := oid(packfile.Blob, content)
	off := int64(1<<31 + 100)
	size := off + 4096
	name := filepath.Join(dir, "pack", "pack-big")
	f, err := os.Create(name + ".pack")
	if err != nil {
		t.Fatal(err)
	}
	hdr := []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01")
	f.WriteAt(hdr, 0)
	if err := f.Truncate(size); err != nil {
		t.Skip("no sparse files")
	}
	entry := append(encHeader(3, uint64(len(content))), zbytes(content)...)
	f.WriteAt(entry, off)
	sum := bytes.Repeat([]byte{0xab}, 20)
	f.WriteAt(sum, size-20)
	f.Close()
	if err := os.WriteFile(name+".idx", buildIdx([]packfile.ID{id}, []int64{off}, sum), 0o644); err != nil {
		t.Fatal(err)
	}
	s := mustOpen(t, dir, Limits{})
	got, err := readBlob(t, s, id, 100)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("%q %v", got, err)
	}
	os.Remove(name + ".pack")
}
