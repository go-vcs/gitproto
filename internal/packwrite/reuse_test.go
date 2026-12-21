package packwrite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"testing"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

func noLimit() Limits { return Limits{MinReuseRatio: -1} }

// A delta whose base the client has: a thin pack keeps it as a REF_DELTA with a
// base outside the pack; a pack that is not thin writes the object whole.
func TestChainThinAndNot(t *testing.T) {
	for _, ofs := range []bool{false, true} {
		t.Run(fmt.Sprint("storedOfs=", ofs), func(t *testing.T) {
			c := newChain(t, ofs, nil)
			store := openStore(t, c.objects)

			pack, st := build(t, store, Request{Want: []packfile.ID{c.c1}, Have: []packfile.ID{c.c0}, Limits: noLimit()})
			if st.Materialised != 1 || st.ThinRef != 0 || st.Objects != 3 {
				t.Errorf("non-thin: %+v", st)
			}
			roundTrip(t, pack, nil)
			if k := kinds(t, pack); count(k, kRef)+count(k, kOfs) != 0 {
				t.Errorf("non-thin pack has deltas: %v", k)
			}

			pack, st = build(t, store, Request{Want: []packfile.ID{c.c1}, Have: []packfile.ID{c.c0}, Thin: true, OfsDelta: true, Limits: noLimit()})
			if st.ThinRef != 1 || st.Materialised != 0 || st.ReusedDelta != 1 {
				t.Errorf("thin: %+v", st)
			}
			if k := kinds(t, pack); count(k, kRef) != 1 {
				t.Errorf("thin delta must be a REF_DELTA: %v", k)
			}
			if _, err := packfile.Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, packfile.Limits{}); err == nil {
				t.Error("a thin pack indexed without its bases")
			}
			got, res := roundTrip(t, pack, store)
			if res.Appended != 1 || len(got) != 3 {
				t.Errorf("appended %d, objects %d", res.Appended, len(got))
			}
			gitAccepts(t, c.repo, pack, []string{c.c1.String()}, []string{c.c0.String()})
		})
	}
}

// A chain that is whole in the pack: its representation follows OfsDelta.
func TestChainFullClone(t *testing.T) {
	for _, stored := range []bool{false, true} {
		for _, want := range []bool{false, true} {
			t.Run(fmt.Sprint("stored=", stored, "/ofs=", want), func(t *testing.T) {
				c := newChain(t, stored, nil)
				store := openStore(t, c.objects)
				pack, st := build(t, store, Request{Want: []packfile.ID{c.c1}, OfsDelta: want, Limits: noLimit()})
				if st.Reused != 6 || st.ReusedDelta != 1 || st.Materialised != 0 {
					t.Errorf("stats %+v", st)
				}
				k := kinds(t, pack)
				if want && (count(k, kOfs) != 1 || count(k, kRef) != 0) || !want && (count(k, kRef) != 1 || count(k, kOfs) != 0) {
					t.Errorf("OfsDelta=%v: kinds %v", want, k)
				}
				roundTrip(t, pack, nil)
				gitAccepts(t, c.repo, pack, []string{c.c1.String()}, nil)
			})
		}
	}
}

// The default ratio refuses a plan that mostly re-deflates.
func TestRatioRefusal(t *testing.T) {
	c := newChain(t, true, nil)
	store := openStore(t, c.objects)
	// want c1 have c0: the delta is materialised, the rest is a few small entries
	_, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{c.c1}, Have: []packfile.ID{c.c0}, Limits: Limits{MinReuseRatio: 0.999}})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("got %v", err)
	}
	if _, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{c.c1}, Limits: Limits{MinReuseRatio: 1.5}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("ratio above 1: got %v", err)
	}
	if _, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{c.c1}, Limits: Limits{MaxObjects: -1, MinReuseRatio: -1}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("negative limit: got %v", err)
	}
}

func writeAll(t *testing.T, store Source, req Request) ([]byte, error) {
	t.Helper()
	p, err := NewPlan(context.Background(), store, req)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var b bytes.Buffer
	err = safeWrite(t, p, context.Background(), &b)
	return b.Bytes(), err
}

func TestCorruptStoredEntries(t *testing.T) {
	flipAll := func(p *pb, pk []byte, crcs []uint32) {
		for i := range crcs {
			crcs[i] ^= 1
		}
	}
	// the body of the first entry (a blob, never read while planning) damaged,
	// the CRC of the idx made to match
	badStream := func(p *pb, pk []byte, crcs []uint32) {
		o, end := p.offs[0], p.offs[1]
		pk[end-6] ^= 0xff
		crcs[0] = crc32.ChecksumIEEE(pk[o:end])
	}
	// the zlib checksum at the end of the stream damaged: the right length
	// inflates, then the check fails
	badAdler := func(p *pb, pk []byte, crcs []uint32) {
		o, end := p.offs[0], p.offs[1]
		pk[end-1] ^= 0xff
		crcs[0] = crc32.ChecksumIEEE(pk[o:end])
	}
	cases := []struct {
		name   string
		tweak  tweakFn
		skip   bool
		wantOK bool
	}{
		{"damaged zlib checksum, right crc", badAdler, false, false},
		{"damaged zlib checksum, stream check off", badAdler, true, true},
		{"wrong crc", flipAll, false, false},
		{"wrong crc, stream check off", flipAll, true, false},
		{"damaged stream, right crc", badStream, false, false},
		{"damaged stream, stream check off", badStream, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ch := newChain(t, true, c.tweak)
			store := openStore(t, ch.objects)
			lim := noLimit()
			lim.SkipStreamCheck = c.skip
			out, err := writeAll(t, store, Request{Want: []packfile.ID{ch.c1}, Limits: lim})
			if c.wantOK {
				if err != nil {
					t.Fatalf("unexpected %v", err)
				}
				return
			}
			if !errors.Is(err, packfile.ErrCorrupt) {
				t.Fatalf("got %v, want ErrCorrupt", err)
			}
			if _, ierr := packfile.Index(context.Background(), bytes.NewReader(out), t.TempDir(), nil, packfile.Limits{}); ierr == nil {
				t.Error("a pack written after a failure was accepted")
			}
		})
	}
}

// Bytes after the zlib stream, inside the entry's span, are not copied.
func TestTrailingBytesInSpanAreDropped(t *testing.T) {
	repo, objects := bareRepo(t)
	body := []byte(text(50, 1))
	p := newPB()
	p.base(packfile.Blob, body)
	blob := p.last()
	// the junk sits after the entry, before the next one: the idx offsets say so
	junk := []byte("JUNKJUNKJUNK")
	tb := treeBody(ent{"f", blob})
	tid := oid(packfile.Tree, tb)
	p.buf.Write(junk) // belongs to the span of the blob
	p.base(packfile.Tree, tb)
	cb := commitBody(tid, 1700000000)
	cid := oid(packfile.Commit, cb)
	p.base(packfile.Commit, cb)
	p.install(t, objects, nil)
	store := openStore(t, objects)
	pack, _ := build(t, store, Request{Want: []packfile.ID{cid}, Limits: noLimit()})
	if bytes.Contains(pack, junk) {
		t.Error("trailing bytes were copied")
	}
	got, _ := roundTrip(t, pack, nil)
	if len(got) != 3 {
		t.Errorf("%d objects", len(got))
	}
	gitAccepts(t, repo, pack, []string{cid.String()}, nil)
}

func TestWrongStoredHeaderSize(t *testing.T) {
	repo, objects := bareRepo(t)
	_ = repo
	body := []byte(text(50, 1))
	p := newPB()
	// a blob entry whose header states a size one too long, with a valid CRC
	p.add(oid(packfile.Blob, body), appendHeader(nil, int(packfile.Blob), uint64(len(body)+1)), zbytes(body))
	blob := p.last()
	tb := treeBody(ent{"f", blob})
	tid := oid(packfile.Tree, tb)
	p.base(packfile.Tree, tb)
	cb := commitBody(tid, 1700000000)
	cid := oid(packfile.Commit, cb)
	p.base(packfile.Commit, cb)
	p.install(t, objects, nil)
	store := openStore(t, objects)
	_, err := writeAll(t, store, Request{Want: []packfile.ID{cid}, Limits: noLimit()})
	if err == nil {
		t.Fatal("a header that disagrees with its stream was copied")
	}
}

// ---- the fake source: limits and delta resolution ----

func (f *fake) full(id packfile.ID, off int64) {
	f.objs[id] = &fobj{typ: packfile.Blob, data: []byte(id.String()), entry: &odb.Entry{
		ID: id, Kind: int(packfile.Blob), Size: 20, ResultSize: 20, Pack: "pack-fake", Offset: off,
		HeaderLen: 2, DataLen: 30,
	}}
}

func blobID(i int) packfile.ID { return oid(packfile.Blob, []byte(fmt.Sprint("blob ", i))) }

func TestLimitsRefuse(t *testing.T) {
	mk := func(n int) (*fake, packfile.ID) {
		f := newFake()
		var bs []packfile.ID
		for i := 0; i < n; i++ {
			bs = append(bs, f.put(packfile.Blob, []byte(fmt.Sprint("blob ", i))))
		}
		return f, f.commitOf(bs)
	}
	f, c := mk(10)
	cases := []struct {
		name string
		lim  Limits
		ok   bool
	}{
		{"fits", Limits{MaxObjects: 12}, true},
		{"one too many", Limits{MaxObjects: 11}, false},
		{"plan bytes", Limits{MaxPlanBytes: 500}, false},
		{"tree too big", Limits{MaxObjectBytes: 100}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.lim.MinReuseRatio = -1
			p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Limits: tc.lim})
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				p.Close()
				return
			}
			if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
				t.Fatalf("got %v, want a refusal for a limit", err)
			}
		})
	}
}

// Limits that make no sense are refused whatever is asked for: with nothing
// wanted, no other refusal can stand in for this one.
func TestBadLimitsAreRefusedFirst(t *testing.T) {
	for _, lim := range []Limits{{MaxObjects: -1}, {MinReuseRatio: 1.5}} {
		if _, err := NewPlan(context.Background(), newFake(), Request{Limits: lim}); !errors.Is(err, ErrRefused) {
			t.Errorf("%+v: got %v", lim, err)
		}
	}
	p, err := NewPlan(context.Background(), newFake(), Request{})
	if err != nil {
		t.Fatalf("the same request with good limits: %v", err)
	}
	p.Close()
}

// A blob asked for by its id that cannot be added ends the plan: it is not left
// out of the pack in silence.
func TestWantedBlobOverTheLimit(t *testing.T) {
	f := newFake()
	want := []packfile.ID{f.put(packfile.Blob, []byte("one")), f.put(packfile.Blob, []byte("two"))}
	for n, ok := range map[int]bool{2: true, 1: false} {
		p, err := NewPlan(context.Background(), f, Request{Want: want, Limits: Limits{MaxObjects: n, MinReuseRatio: -1}})
		if ok {
			if err != nil || p.Len() != 2 {
				t.Fatalf("MaxObjects %d: %v", n, err)
			}
			p.Close()
		} else if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("MaxObjects %d: got %v, want a refusal for a limit", n, err)
		}
	}
}

func TestDeltaWorkLimit(t *testing.T) {
	f := newFake()
	base, d := blobID(0), blobID(1)
	f.full(base, 100)
	f.delta(d, base, 300)
	have := f.commitOf([]packfile.ID{base})
	wtree := f.put(packfile.Tree, treeBody(ent{"f00000000", base}, ent{"f00000001", d}))
	want := f.put(packfile.Commit, commitBody(wtree, 1700000100, have))
	// the client has the base and the pack is not thin: the delta is
	// materialised, from a base of 20 bytes, with a delta of 10 and a result of
	// 20, and one link: that is the work the limit bounds
	const work = 20 + 10 + 20 + linkWork
	for _, tc := range []struct {
		max int64
		ok  bool
	}{{work, true}, {work - 1, false}} {
		lim := noLimit()
		lim.MaxDeltaWork = tc.max
		p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{want}, Have: []packfile.ID{have}, Limits: lim})
		if tc.ok {
			if err != nil {
				t.Fatalf("MaxDeltaWork %d: %v", tc.max, err)
			}
			if p.Stats().Materialised < 1 {
				t.Errorf("%+v", p.Stats())
			}
			p.Close()
		} else if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
			t.Fatalf("MaxDeltaWork %d: got %v", tc.max, err)
		}
	}
	// reused deltas cost no work
	f2, c := chainFake(5)
	lim := noLimit()
	lim.MaxDeltaWork = 1
	lim.MaxObjectBytes = 1 << 20
	p, err := NewPlan(context.Background(), f2, Request{Want: []packfile.ID{c}, Limits: lim})
	if err != nil {
		t.Fatalf("reused deltas counted as work: %v", err)
	}
	p.Close()
}

func chainFake(n int) (*fake, packfile.ID) {
	f := newFake()
	var bs []packfile.ID
	f.full(blobID(0), 100)
	bs = append(bs, blobID(0))
	for i := 1; i <= n; i++ {
		f.delta(blobID(i), blobID(i-1), int64(100+i*100))
		bs = append(bs, blobID(i))
	}
	return f, f.commitOf(bs)
}

func TestDepthCap(t *testing.T) {
	for _, tc := range []struct{ cap, wholes int }{{0, 1}, {50, 1}, {10, 5}} {
		t.Run(fmt.Sprint("cap=", tc.cap), func(t *testing.T) {
			f, c := chainFake(59)
			lim := noLimit()
			lim.MaxDeltaDepth = tc.cap
			p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, OfsDelta: true, Limits: lim})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			// the commit and the tree are loose, so they are materialised too
			if st := p.Stats(); st.Materialised != tc.wholes+2 || st.ReusedDelta != 59-tc.wholes {
				t.Errorf("%+v, want %d whole deltas", st, tc.wholes)
			}
		})
	}
}

// Two packs may each hold a delta over an object of the other's: no chain goes
// round, since each base is also whole in the pack of its delta, but the pack
// written has one copy of each object, and there one of them must be whole.
func TestDeltaCycles(t *testing.T) {
	a, b := blobID(1), blobID(2)
	for name, build := range map[string]func(f *fake) []packfile.ID{
		"two": func(f *fake) []packfile.ID {
			f.delta(a, b, 100)
			f.delta(b, a, 200)
			return []packfile.ID{a, b}
		},
		"self": func(f *fake) []packfile.ID {
			f.delta(a, a, 100)
			return []packfile.ID{a}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			c := f.commitOf(build(f))
			f.twin(a, 100)
			f.twin(b, 200)
			p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, OfsDelta: true, Limits: noLimit()})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			st := p.Stats()
			if name == "two" && (st.ReusedDelta != 1 || st.Materialised != 3) {
				t.Errorf("%+v", st)
			}
			if name == "self" && (st.ReusedDelta != 0 || st.Materialised != 3) {
				t.Errorf("%+v", st)
			}
		})
	}
}

func TestIncludeTagChainBound(t *testing.T) {
	f := newFake()
	c := f.commitOf(nil)
	// a tag of a tag of ... longer than the bound
	prev, prevT := c, packfile.Commit
	for i := 0; i < maxTagHops+5; i++ {
		body := fmt.Sprintf("object %s\ntype %s\ntag t%d\ntagger A <a@example.com> 1 +0000\n\nm\n", prev, prevT, i)
		prev = f.put(packfile.Tag, []byte(body))
		prevT = packfile.Tag
	}
	_, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{prev}, Limits: noLimit()})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("got %v", err)
	}
}
