package odb

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// handPack installs a pack of a base blob, an OFS_DELTA and a REF_DELTA over it,
// and one more base, with real CRC32s. It returns the ids in pack order.
func handPack(t *testing.T) (dir string, ids []packfile.ID, p *pb) {
	t.Helper()
	dir = newObjects(t)
	p = newPB()
	base := bytes.Repeat([]byte("base content "), 20)
	b0 := p.base(packfile.Blob, base)
	want1 := append(append([]byte(nil), base...), "ofs"...)
	p.ofs(packfile.Blob, b0, len(base), want1)
	want2 := append(append([]byte(nil), base...), "ref delta"...)
	p.ref(packfile.Blob, p.ids[0], len(base), want2)
	p.base(packfile.Tree, []byte("another"))
	p.install(t, dir)
	return dir, append([]packfile.ID(nil), p.ids...), p
}

func TestLocateHandBuilt(t *testing.T) {
	dir, ids, p := handPack(t)
	s := mustOpen(t, dir, Limits{})
	ctx := context.Background()
	pk := p.bytes()
	crcs := p.crcs(pk)
	for i, id := range ids {
		e, err := s.Locate(ctx, id)
		if err != nil {
			t.Fatalf("Locate(%d): %v", i, err)
		}
		if e.Loose || e.Offset != p.offs[i] || e.CRC != crcs[i] {
			t.Fatalf("entry %d = %+v, want offset %d crc %08x", i, e, p.offs[i], crcs[i])
		}
		if want := [20]byte(pk[len(pk)-20:]); e.PackSum != want {
			t.Fatalf("PackSum %x, want %x", e.PackSum, want)
		}
		end := int64(len(pk) - 20)
		if i+1 < len(ids) {
			end = p.offs[i+1]
		}
		if int64(e.HeaderLen)+e.DataLen != end-p.offs[i] {
			t.Fatalf("entry %d: header %d + data %d != %d", i, e.HeaderLen, e.DataLen, end-p.offs[i])
		}
		if err := e.VerifyCRC(ctx); err != nil {
			t.Fatalf("VerifyCRC(%d): %v", i, err)
		}
		raw, err := io.ReadAll(e.RawEntry())
		if err != nil || !bytes.Equal(raw, pk[p.offs[i]:end]) {
			t.Fatalf("RawEntry(%d) differs: %v", i, err)
		}
		data, err := io.ReadAll(e.Raw())
		if err != nil || !bytes.Equal(data, pk[p.offs[i]+int64(e.HeaderLen):end]) {
			t.Fatalf("Raw(%d) differs: %v", i, err)
		}
		switch i {
		case 0, 3:
			if e.BaseID != (packfile.ID{}) || e.Size != e.ResultSize {
				t.Fatalf("base entry %d: %+v", i, e)
			}
		case 1:
			if e.Kind != KindOfsDelta || e.BaseID != ids[0] || e.BaseOffset != p.offs[0] || e.ResultSize != 260+3 {
				t.Fatalf("ofs entry: %+v", e)
			}
		case 2:
			if e.Kind != KindRefDelta || e.BaseID != ids[0] || e.ResultSize != 260+9 {
				t.Fatalf("ref entry: %+v", e)
			}
		}
		got, err := s.ObjectAt(ctx, e.Pack, e.Offset)
		if err != nil || got != id {
			t.Fatalf("ObjectAt(%d) = %v %v", e.Offset, got, err)
		}
		e.Close()
		e.Close()
	}
	if _, err := s.ObjectAt(ctx, "pack-none", 12); !errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("ObjectAt of a missing pack: %v", err)
	}
	e, _ := s.Locate(ctx, ids[0])
	defer e.Close()
	if _, err := s.ObjectAt(ctx, e.Pack, p.offs[1]+1); !errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("ObjectAt inside an entry: %v", err)
	}
	if _, err := s.Locate(ctx, packfile.ID{0x42}); !errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("Locate of a missing object: %v", err)
	}
}

func TestVerifyCRCDetectsCorruption(t *testing.T) {
	dir, ids, p := handPack(t)
	pack := lastPack + ".pack"
	pk, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	// flip one byte inside the compressed data of entry 1, after its header
	s0 := mustOpen(t, dir, Limits{})
	e0, err := s0.Locate(context.Background(), ids[1])
	if err != nil {
		t.Fatal(err)
	}
	at := e0.Offset + int64(e0.HeaderLen) + e0.DataLen/2
	e0.Close()
	pk[at] ^= 0x55
	if err := os.WriteFile(pack, pk, 0o644); err != nil {
		t.Fatal(err)
	}
	s := mustOpen(t, dir, Limits{})
	for i, id := range ids {
		e, err := s.Locate(context.Background(), id)
		if err != nil {
			t.Fatalf("Locate(%d): %v", i, err)
		}
		err = e.VerifyCRC(context.Background())
		if i == 1 && !errors.Is(err, packfile.ErrCorrupt) {
			t.Fatalf("corrupted entry: VerifyCRC = %v", err)
		}
		if i != 1 && err != nil {
			t.Fatalf("clean entry %d: %v", i, err)
		}
		e.Close()
	}
	_ = p
	ctx, cancel := context.WithCancel(context.Background())
	e, _ := s.Locate(context.Background(), ids[0])
	defer e.Close()
	cancel()
	if err := e.VerifyCRC(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled VerifyCRC: %v", err)
	}
}

func TestLocateLoose(t *testing.T) {
	dir := newObjects(t)
	body := []byte("hello loose")
	id := oid(packfile.Blob, body)
	writeLoose(t, dir, id, looseRaw("blob", body))
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if !e.Loose || e.Kind != KindBlob || e.Size != uint64(len(body)) || e.ResultSize != e.Size {
		t.Fatalf("%+v", e)
	}
	if err := e.VerifyCRC(context.Background()); !errors.Is(err, ErrNoCRC) {
		t.Fatalf("VerifyCRC on a loose object: %v", err)
	}
	if n, _ := io.Copy(io.Discard, e.Raw()); n != 0 {
		t.Fatalf("Raw of a loose object has %d bytes", n)
	}
}

// verifyPackLine is a line of `git verify-pack -v`.
type verifyPackLine struct {
	id        packfile.ID
	typ       string
	size      uint64
	sizeInPak int64
	offset    int64
	depth     int
	base      packfile.ID
}

func gitVerifyPack(t *testing.T, repo string) []verifyPackLine {
	t.Helper()
	var res []verifyPackLine
	packs, err := filepath.Glob(filepath.Join(objDir(repo), "pack", "*.idx"))
	must(t, err)
	if len(packs) == 0 {
		t.Fatal("no pack")
	}
	for _, ix := range packs {
		for _, ln := range strings.Split(string(git(t, repo, "verify-pack", "-v", ix)), "\n") {
			f := strings.Fields(ln)
			if len(f) != 5 && len(f) != 7 {
				continue
			}
			id, err := packfile.ParseID(f[0])
			if err != nil {
				continue
			}
			var l verifyPackLine
			l.id, l.typ = id, f[1]
			sz, e1 := strconv.ParseUint(f[2], 10, 64)
			sp, e2 := strconv.ParseInt(f[3], 10, 64)
			off, e3 := strconv.ParseInt(f[4], 10, 64)
			if e1 != nil || e2 != nil || e3 != nil {
				t.Fatalf("verify-pack line %q", ln)
			}
			l.size, l.sizeInPak, l.offset = sz, sp, off
			if len(f) == 7 {
				l.depth, err = strconv.Atoi(f[5])
				must(t, err)
				l.base, err = packfile.ParseID(f[6])
				must(t, err)
			}
			res = append(res, l)
		}
	}
	return res
}

func typeName(k int) string {
	switch k {
	case KindCommit:
		return "commit"
	case KindTree:
		return "tree"
	case KindBlob:
		return "blob"
	case KindTag:
		return "tag"
	}
	return "?"
}

// checkAgainstVerifyPack compares Locate with every line git verify-pack prints.
func checkAgainstVerifyPack(t *testing.T, repo string, wantDelta func(ofs, ref int)) {
	t.Helper()
	s := mustOpen(t, objDir(repo), Limits{})
	ctx := context.Background()
	lines := gitVerifyPack(t, repo)
	if len(lines) < 40 {
		t.Fatalf("only %d objects", len(lines))
	}
	final := map[packfile.ID]uint64{}
	for _, o := range allObjects(t, repo) {
		final[o.id] = uint64(len(o.data))
	}
	var ofs, ref int
	for _, l := range lines {
		e, err := s.Locate(ctx, l.id)
		if err != nil {
			t.Fatalf("Locate(%s): %v", l.id, err)
		}
		// verify-pack's size column is the inflated size of the entry's own data:
		// the delta payload for a delta, not the object
		if e.Loose || e.Offset != l.offset || int64(e.HeaderLen)+e.DataLen != l.sizeInPak || e.Size != l.size {
			t.Fatalf("%s: got offset %d in-pack %d size %d, verify-pack %d %d %d", l.id, e.Offset, int64(e.HeaderLen)+e.DataLen, e.Size, l.offset, l.sizeInPak, l.size)
		}
		if e.ResultSize != final[l.id] {
			t.Fatalf("%s: result size %d, git has %d", l.id, e.ResultSize, final[l.id])
		}
		if err := e.VerifyCRC(ctx); err != nil {
			t.Fatalf("%s: %v", l.id, err)
		}
		depth, kind, cur := 0, e.Kind, e
		for kind == KindOfsDelta || kind == KindRefDelta {
			if depth == 0 {
				if kind == KindOfsDelta {
					ofs++
				} else {
					ref++
				}
				if cur.BaseID != l.base {
					t.Fatalf("%s: base %s, verify-pack %s", l.id, cur.BaseID, l.base)
				}
			}
			next, err := s.Locate(ctx, cur.BaseID)
			if err != nil {
				t.Fatalf("%s: base %s: %v", l.id, cur.BaseID, err)
			}
			if cur != e {
				cur.Close()
			}
			cur, kind = next, next.Kind
			depth++
		}
		if cur != e {
			cur.Close()
		}
		if typeName(kind) != l.typ || depth != l.depth {
			t.Fatalf("%s: type %s depth %d, verify-pack %s %d", l.id, typeName(kind), depth, l.typ, l.depth)
		}
		e.Close()
	}
	wantDelta(ofs, ref)
}

func TestLocateOracleLooseObjects(t *testing.T) {
	repo := newRepo(t, 8)
	s := mustOpen(t, objDir(repo), Limits{})
	for _, o := range allObjects(t, repo) {
		e, err := s.Locate(context.Background(), o.id)
		if err != nil || !e.Loose || e.Kind != int(o.typ) || e.Size != uint64(len(o.data)) {
			t.Fatalf("Locate(%s) = %+v %v, want loose type %v size %d", o.id, e, err, o.typ, len(o.data))
		}
		e.Close()
	}
}

func TestLocateOracleOFS(t *testing.T) {
	repo := newRepo(t, 30)
	git(t, repo, "repack", "-adf", "--depth=50", "--window=100")
	checkAgainstVerifyPack(t, repo, func(ofs, ref int) {
		if ofs == 0 || ref != 0 {
			t.Fatalf("expected OFS deltas only, got %d OFS %d REF", ofs, ref)
		}
	})
}

func TestLocateOracleREF(t *testing.T) {
	repo := newRepo(t, 30)
	git(t, repo, "-c", "repack.useDeltaBaseOffset=false", "repack", "-adf", "--depth=20", "--window=50")
	checkAgainstVerifyPack(t, repo, func(ofs, ref int) {
		if ref == 0 || ofs != 0 {
			t.Fatalf("expected REF deltas only, got %d OFS %d REF", ofs, ref)
		}
	})
}

// readRevTable returns the idx positions of a git .rev file.
func readRevTable(t *testing.T, path string, n int) []uint32 {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	if len(b) != 12+4*n+40 || string(b[:4]) != "RIDX" {
		t.Fatalf("%s: %d bytes for %d objects", path, len(b), n)
	}
	out := make([]uint32, n)
	for i := range out {
		out[i] = binary.BigEndian.Uint32(b[12+4*i:])
	}
	return out
}

func TestRevIndexEqualsGitRev(t *testing.T) {
	repo := newRepo(t, 30)
	git(t, repo, "-c", "pack.writeReverseIndex=true", "repack", "-adf", "--depth=50", "--window=100")
	revs, err := filepath.Glob(filepath.Join(objDir(repo), "pack", "*.rev"))
	must(t, err)
	if len(revs) != 1 {
		t.Fatalf("git wrote %d .rev files", len(revs))
	}
	s := mustOpen(t, objDir(repo), Limits{})
	p := s.packs.Load().list[0]
	want := readRevTable(t, revs[0], p.idx.n)
	built, err := buildRev(p.idx)
	must(t, err)
	if !equalU32(built, want) {
		t.Fatal("the order built from the idx differs from git's .rev")
	}
	// the .rev is loaded and accepted by loadRev too
	loaded, err := s.loadRev(context.Background(), p)
	if err != nil || !equalU32(loaded, want) {
		t.Fatalf("loadRev: %v", err)
	}
	// and without a .rev, a store derives the same order
	must(t, os.Remove(revs[0]))
	s2 := mustOpen(t, objDir(repo), Limits{})
	r, err := s2.revIndex(context.Background(), s2.packs.Load().list[0])
	if err != nil || !equalU32(r.order, want) {
		t.Fatalf("revIndex without .rev: %v", err)
	}
}

func equalU32(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// revFile builds a .rev file for the order and the pack checksum.
func revFile(order []uint32, packSum [20]byte) []byte {
	b := []byte("RIDX\x00\x00\x00\x01\x00\x00\x00\x01")
	for _, v := range order {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	b = append(b, packSum[:]...)
	sum := sha1.Sum(b)
	return append(b, sum[:]...)
}

func TestRevFileRefusals(t *testing.T) {
	dir, ids, _ := handPack(t)
	name := lastPack + ".rev"
	probe := mustOpen(t, dir, Limits{})
	p := probe.packs.Load().list[0]
	good, err := buildRev(p.idx)
	must(t, err)
	sum := p.idx.packSum
	resum := func(b []byte) []byte { // recompute the trailing checksum after a mutation
		s := sha1.Sum(b[:len(b)-20])
		copy(b[len(b)-20:], s[:])
		return b
	}
	mut := func(f func(b []byte) []byte) []byte { return f(revFile(good, sum)) }
	dup := append([]uint32(nil), good...)
	dup[1] = dup[0]
	swapped := append([]uint32(nil), good...)
	swapped[0], swapped[1] = swapped[1], swapped[0]
	big := append([]uint32(nil), good...)
	big[3] = 1 << 31
	cases := []struct {
		name string
		file []byte
		want error
	}{
		{"bad magic", mut(func(b []byte) []byte { b[0] = 'X'; return resum(b) }), packfile.ErrCorrupt},
		{"version 2", mut(func(b []byte) []byte { b[7] = 2; return resum(b) }), ErrUnsupported},
		{"sha256 id", mut(func(b []byte) []byte { b[11] = 2; return resum(b) }), ErrUnsupported},
		{"short", revFile(good, sum)[:30], packfile.ErrCorrupt},
		{"long", append(revFile(good, sum), 0), packfile.ErrCorrupt},
		{"another pack", revFile(good, [20]byte{1}), packfile.ErrCorrupt},
		{"bad checksum", mut(func(b []byte) []byte { b[len(b)-1] ^= 1; return b }), packfile.ErrCorrupt},
		{"duplicate position", revFile(dup, sum), packfile.ErrCorrupt},
		{"not in offset order", revFile(swapped, sum), packfile.ErrCorrupt},
		{"position out of range", revFile(big, sum), packfile.ErrCorrupt},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			must(t, os.WriteFile(name, c.file, 0o644))
			s := mustOpen(t, dir, Limits{})
			e, err := s.Locate(context.Background(), ids[1])
			if err == nil {
				e.Close()
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("Locate = %v, want %v", err, c.want)
			}
		})
	}
	must(t, os.WriteFile(name, revFile(good, sum), 0o644))
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[1])
	if err != nil {
		t.Fatalf("a good .rev is refused: %v", err)
	}
	e.Close()
}

func TestRevIndexIdxDuplicateOffsetRefused(t *testing.T) {
	dir := newObjects(t)
	p := newPB()
	a := p.base(packfile.Blob, []byte("a"))
	b := packfile.ID{0x01}
	p.ids = append(p.ids, b)
	p.offs = append(p.offs, a) // two objects claim one entry
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{TrustPackIndex: true})
	if _, err := s.Locate(context.Background(), b); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("Locate with duplicate offsets: %v", err)
	}
}

func TestRevIndexCountsAgainstIdxBudget(t *testing.T) {
	dir, ids, _ := handPack(t)
	probe := mustOpen(t, dir, Limits{})
	budget := probe.idxTotal
	s := mustOpen(t, dir, Limits{MaxIdxTotalBytes: budget})
	if _, err := s.Locate(context.Background(), ids[0]); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("Locate over the budget: %v", err)
	}
	if s.idxTotal != budget {
		t.Fatalf("idxTotal moved from %d to %d after a refusal", budget, s.idxTotal)
	}
	s = mustOpen(t, dir, Limits{MaxIdxTotalBytes: budget + revBytes(4)})
	e, err := s.Locate(context.Background(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	if s.idxTotal != budget+revBytes(4) {
		t.Fatalf("idxTotal %d, want %d", s.idxTotal, budget+revBytes(4))
	}
}

// A delta whose header claims an enormous size, an OFS offset pointing outside
// the pack and a REF delta to nothing are refused without a large allocation.
func TestLocateCorruptPackRefusedUnderMemoryLimit(t *testing.T) {
	old := debug.SetMemoryLimit(128 << 20)
	defer debug.SetMemoryLimit(old)
	dir := newObjects(t)
	p := newPB()
	base := p.base(packfile.Blob, []byte("base"))
	// a delta that claims 2^40 bytes of payload over a few stored bytes
	hugeID := packfile.ID{0xa1}
	p.add(hugeID, encHeader(6, 1<<40), encOfs(uint64(int64(p.buf.Len())-base)), zbytes([]byte{1, 1}))
	// an OFS offset reaching back before the pack header
	farID := packfile.ID{0xa2}
	p.add(farID, encHeader(6, 4), encOfs(1<<30), zbytes([]byte{4, 4, 0, 0}))
	// an OFS offset into the middle of an entry
	midID := packfile.ID{0xa3}
	p.add(midID, encHeader(6, 4), encOfs(uint64(int64(p.buf.Len())-base-1)), zbytes([]byte{4, 4, 0, 0}))
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{TrustPackIndex: true})
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, id := range []packfile.ID{hugeID, farID, midID} {
		e, err := s.Locate(context.Background(), id)
		if err == nil {
			e.Close()
			t.Fatalf("Locate(%s) accepted a corrupt entry", id)
		}
		if !errors.Is(err, packfile.ErrCorrupt) && !errors.Is(err, packfile.ErrLimit) {
			t.Fatalf("Locate(%s) = %v", id, err)
		}
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8<<20 {
		t.Fatalf("refusals allocated %d bytes", grew)
	}
}

func TestLocateClosedStore(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[0])
	must(t, err)
	s.Close()
	if _, err := s.Locate(context.Background(), ids[0]); !errors.Is(err, ErrClosed) {
		t.Fatalf("Locate after Close: %v", err)
	}
	// an Entry taken before Close keeps its pack readable until it is closed
	if err := e.VerifyCRC(context.Background()); err != nil {
		t.Fatalf("VerifyCRC after store Close: %v", err)
	}
	must(t, e.Close())
}

// Base goes where Read goes: an OFS_DELTA to the copy in its own pack, a
// REF_DELTA to the copy the store finds first.
func TestBase(t *testing.T) {
	ctx := context.Background()
	dir := newObjects(t)
	v := func(i int) []byte { return bytes.Repeat([]byte(strconv.Itoa(i)+" content "), 20) }
	// Two packs, installed in turn: in each, v(1) is a delta over v(0) and is the
	// base of deltas of both kinds that only this pack has.
	var packs [2]*pb
	for i := range packs {
		p := newPB()
		b0 := p.base(packfile.Blob, v(0))
		if i == 1 {
			b0 = p.base(packfile.Blob, v(9)) // so that the offsets differ
		}
		base := v(0)
		if i == 1 {
			base = v(9)
		}
		b1 := p.ofs(packfile.Blob, b0, len(base), v(1))
		id1 := p.ids[len(p.ids)-1]
		p.ofs(packfile.Blob, b1, len(v(1)), v(10+i))
		p.ref(packfile.Blob, id1, len(v(1)), v(20+i))
		p.install(t, dir)
		packs[i] = p
	}
	s := mustOpen(t, dir, Limits{})
	for i, p := range packs {
		n := len(p.ids)
		id1, off1 := p.ids[n-3], p.offs[n-3]
		first, err := s.Locate(ctx, id1)
		must(t, err)
		ofs, err := s.Locate(ctx, p.ids[n-2])
		must(t, err)
		b, err := s.Base(ctx, ofs)
		must(t, err)
		if b.ID != id1 || b.Offset != off1 || b.Pack != ofs.Pack || b.PackSum != ofs.PackSum {
			t.Errorf("pack %d: base of the OFS_DELTA = %+v, want offset %d of its pack", i, b, off1)
		}
		must(t, b.VerifyCRC(ctx))
		ref, err := s.Locate(ctx, p.ids[n-1])
		must(t, err)
		r, err := s.Base(ctx, ref)
		must(t, err)
		if r.ID != id1 || r.Offset != first.Offset || r.Pack != first.Pack {
			t.Errorf("pack %d: base of the REF_DELTA = %+v, want %+v", i, r, first)
		}
		// the one under it is not a delta
		w, err := s.Base(ctx, b)
		must(t, err)
		if w.Offset != p.offs[n-4] {
			t.Errorf("pack %d: %+v", i, w)
		}
		if e, err := s.Base(ctx, w); err == nil || e != nil {
			t.Errorf("pack %d: the base of a whole object: %+v", i, e)
		}
		// a whole object is refused by its kind, even with a base offset that
		// points at a real entry of its pack
		forged := *w
		forged.BaseOffset, forged.BaseID = off1, id1
		if e, err := s.Base(ctx, &forged); err == nil || e != nil || !strings.Contains(err.Error(), "not stored as a delta") {
			t.Errorf("pack %d: the base of a whole object with a base offset: %+v, %v", i, e, err)
		}
		// Base takes a reference of its own, and leaves e open
		must(t, ofs.VerifyCRC(ctx))
		must(t, ofs.Close())
		must(t, b.VerifyCRC(ctx))
		noPanic(t, "Base of a closed Entry", func() {
			if e, err := s.Base(ctx, ofs); !errors.Is(err, ErrClosed) || e != nil {
				t.Errorf("pack %d: Base of a closed Entry: %+v, %v", i, e, err)
			}
		})
		gone, cancel := context.WithCancel(ctx)
		cancel()
		for _, e := range []*Entry{b, ref} {
			if _, err := s.Base(gone, e); !errors.Is(err, context.Canceled) {
				t.Errorf("pack %d: Base with a cancelled context: %v", i, err)
			}
		}
		for _, e := range []*Entry{first, b, ref, r, w} {
			must(t, e.Close())
		}
	}
	// the base offset is checked, and a missing base is told
	e, err := s.Locate(ctx, packs[0].ids[2])
	must(t, err)
	defer e.Close()
	bad := *e
	bad.BaseOffset++
	if _, err := s.Base(ctx, &bad); !errors.Is(err, packfile.ErrCorrupt) {
		t.Errorf("a base offset inside an entry: %v", err)
	}
	bad = *e
	bad.Kind, bad.BaseID = KindRefDelta, packfile.ID{0x42}
	if _, err := s.Base(ctx, &bad); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("a missing base: %v", err)
	}
	s.Close()
	// e is still open, so its pack is held: only the store's flag refuses
	noPanic(t, "Base after Close", func() {
		if b, err := s.Base(ctx, e); !errors.Is(err, ErrClosed) || b != nil {
			t.Errorf("Base after Close: %+v, %v", b, err)
		}
	})
}

func FuzzRevIndex(f *testing.F) {
	for _, s := range fuzzRevSeeds() {
		f.Add(s)
	}
	dir := f.TempDir()
	must0(os.MkdirAll(filepath.Join(dir, "pack"), 0o755))
	pk, ix, ids, name := handPackBytes()
	must0(os.WriteFile(filepath.Join(dir, "pack", name+".pack"), pk, 0o644))
	must0(os.WriteFile(filepath.Join(dir, "pack", name+".idx"), ix, 0o644))
	revPath := filepath.Join(dir, "pack", name+".rev")
	f.Fuzz(func(t *testing.T, rev []byte) {
		must(t, os.WriteFile(revPath, rev, 0o644))
		s, err := Open(dir, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, id := range ids {
			e, err := s.Locate(context.Background(), id)
			if err != nil {
				if !errors.Is(err, packfile.ErrCorrupt) && !errors.Is(err, ErrUnsupported) {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if e.Offset < packHeader || e.DataLen <= 0 || e.Offset+int64(e.HeaderLen)+e.DataLen > int64(len(pk))-20 {
				t.Fatalf("entry out of the pack: %+v", e)
			}
			got, err := s.ObjectAt(context.Background(), e.Pack, e.Offset)
			if err != nil || got != id {
				t.Fatalf("ObjectAt = %v %v, want %v", got, err, id)
			}
			e.Close()
		}
	})
}

func must0(err error) {
	if err != nil {
		panic(err)
	}
}

// handPackBytes builds the pack of handPack without a testing.T.
func handPackBytes() (pk, ix []byte, ids []packfile.ID, name string) {
	p := newPB()
	base := bytes.Repeat([]byte("base content "), 20)
	b0 := p.base(packfile.Blob, base)
	p.ofs(packfile.Blob, b0, len(base), append(append([]byte(nil), base...), "ofs"...))
	p.ref(packfile.Blob, p.ids[0], len(base), append(append([]byte(nil), base...), "ref delta"...))
	p.base(packfile.Tree, []byte("another"))
	pk = p.bytes()
	ix = buildIdxCRC(p.ids, p.offs, p.crcs(pk), pk[len(pk)-20:])
	return pk, ix, p.ids, "pack-fuzz"
}

// fuzzRevSeeds are a good .rev and its one-byte mutations.
func fuzzRevSeeds() [][]byte {
	pk, ix, _, _ := handPackBytes()
	x, err := parseIdx(ix, int64(len(pk)))
	must0(err)
	order, err := buildRev(x)
	must0(err)
	good := revFile(order, x.packSum)
	seeds := [][]byte{good, nil, good[:12], good[:len(good)-1]}
	for _, at := range []int{0, 7, 11, 12, 15, len(good) - 41, len(good) - 1} {
		m := append([]byte(nil), good...)
		m[at] ^= 0x80
		seeds = append(seeds, m)
	}
	return seeds
}

// BenchmarkRevIndexBuild: the reverse index of a 30 000-object pack, built by
// sorting the idx offsets (what a store does when git wrote no .rev).
func BenchmarkRevIndexBuild(b *testing.B) {
	x := synthIdx(b, 30000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := buildRev(x); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRevIndexLoad: the same index read from a git-format .rev file.
func BenchmarkRevIndexLoad(b *testing.B) {
	x := synthIdx(b, 30000)
	order, err := buildRev(x)
	must(b, err)
	dir := newObjects(b)
	name := "pack-bench"
	must(b, os.WriteFile(filepath.Join(dir, "pack", name+".rev"), revFile(order, x.packSum), 0o644))
	s := mustOpen(b, dir, Limits{})
	p := &pack{name: name, idx: x}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.loadRev(context.Background(), p); err != nil {
			b.Fatal(err)
		}
	}
}

// synthIdx is the idx of a pack of n objects whose entries are 40 bytes each,
// listed in an order unrelated to the id order.
func synthIdx(tb testing.TB, n int) *idx {
	tb.Helper()
	ids := make([]packfile.ID, n)
	offs := make([]int64, n)
	for i := range ids {
		h := sha1.Sum([]byte(strconv.Itoa(i)))
		ids[i] = packfile.ID(h)
		offs[i] = 12 + 40*int64((i*7919)%n)
	}
	size := 12 + 40*int64(n) + 20
	x, err := parseIdx(buildIdx(ids, offs, make([]byte, 20)), size)
	must(tb, err)
	return x
}
