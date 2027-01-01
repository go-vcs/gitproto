package odb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// noPanic runs f and reports a panic as a failed assertion: a guard that is
// only held by the crash of the code after it is not held.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: panicked: %v", what, r)
		}
	}()
	f()
}

// installTrusted writes p as a pack whose idx records offsets as given, with
// zero CRCs: for packs that lie, opened with TrustPackIndex.
func installTrusted(t testing.TB, dir string, p *pb) {
	t.Helper()
	pk := p.bytes()
	installRaw(t, dir, pk, buildIdx(p.ids, p.offs, pk[len(pk)-20:]))
}

func trusted() Limits { return Limits{TrustPackIndex: true} }

// addDelta appends an OFS_DELTA over the entry at base whose payload is stored
// as is (it need not be a valid delta).
func addDelta(p *pb, id packfile.ID, base int64, payload []byte) int64 {
	off := int64(p.buf.Len())
	return p.add(id, encHeader(6, uint64(len(payload))), encOfs(uint64(off-base)), zbytes(payload))
}

func readAll(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	must(t, err)
	return b
}

// First in the file on purpose: without one of these guards, any later test that
// reads an entry crashes or never returns, and nothing says which guard is gone.
func TestEntryBasics(t *testing.T) {
	noPanic(t, "a loose entry holds no pack", func() {
		e := &Entry{Loose: true}
		if n := len(readAll(t, e.Raw())); n != 0 {
			t.Errorf("Raw of a loose entry has %d bytes", n)
		}
		if err := e.Close(); err != nil {
			t.Errorf("Close of a loose entry = %v", err)
		}
	})

	dir, _, _ := handPack(t) // no .rev
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	ctx, cancel := context.WithTimeout(context.Background(), waitMax)
	defer cancel()
	noPanic(t, "reverse index without a .rev", func() {
		first, err := s.revIndex(ctx, p)
		if err != nil || first == nil {
			t.Fatalf("made: %v %v", first, err)
		}
		again, err := s.revIndex(ctx, p)
		if err != nil || again != first {
			t.Fatalf("asked again: %v, same index %v", err, again == first)
		}
	})
}

func TestEntryAfterClose(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	ctx := context.Background()
	e, err := s.Locate(ctx, ids[1])
	must(t, err)
	if len(readAll(t, e.Raw())) == 0 || len(readAll(t, e.RawEntry())) == 0 {
		t.Fatal("an open entry reads nothing")
	}
	must(t, e.Close())
	noPanic(t, "Raw after Close", func() {
		if n := len(readAll(t, e.Raw())); n != 0 {
			t.Errorf("Raw after Close has %d bytes", n)
		}
	})
	noPanic(t, "RawEntry after Close", func() {
		if n := len(readAll(t, e.RawEntry())); n != 0 {
			t.Errorf("RawEntry after Close has %d bytes", n)
		}
	})
	noPanic(t, "VerifyCRC after Close", func() {
		err := e.VerifyCRC(ctx)
		if !errors.Is(err, ErrClosed) || errors.Is(err, packfile.ErrCorrupt) {
			t.Errorf("VerifyCRC after Close = %v, want ErrClosed", err)
		}
	})
	noPanic(t, "second Close", func() {
		if err := e.Close(); err != nil {
			t.Errorf("second Close = %v", err)
		}
	})
}

func TestVerifyCRCShortEntry(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[0])
	must(t, err)
	defer e.Close()
	// the pack shrinks under the open file: the entry is shorter than recorded
	must(t, os.Truncate(lastPack+".pack", e.Offset+int64(e.HeaderLen)+1))
	err = e.VerifyCRC(context.Background())
	if !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), "shorter than recorded") {
		t.Fatalf("VerifyCRC of a truncated entry = %v", err)
	}
}

func TestVerifyCRCReadError(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[0])
	must(t, err)
	defer e.Close()
	e.held().f.Close() // every later read fails with os.ErrClosed
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.VerifyCRC(ctx); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("VerifyCRC over a failing file = %v, want os.ErrClosed", err)
	}
}

func TestClosedStoreDoesNoWork(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[0])
	must(t, err)
	name := e.Pack
	e.Close()
	s.Close()
	ctx := context.Background()
	if n := testing.AllocsPerRun(20, func() { s.Locate(ctx, ids[0]) }); n != 0 {
		t.Errorf("Locate on a closed store allocates %v times", n)
	}
	if n := testing.AllocsPerRun(20, func() { s.ObjectAt(ctx, name, 12) }); n != 0 {
		t.Errorf("ObjectAt on a closed store allocates %v times", n)
	}
	if _, err := s.ObjectAt(ctx, name, 12); !errors.Is(err, ErrClosed) {
		t.Errorf("ObjectAt on a closed store: %v", err)
	}
}

func TestLocateRescanSeam(t *testing.T) {
	old := afterMiss
	defer func() { afterMiss = old }()
	misses := 0
	afterMiss = func() { misses++ }
	ctx := context.Background()

	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	r0 := p.refs.Load()
	e, err := s.Locate(ctx, ids[0])
	must(t, err)
	if misses != 0 {
		t.Fatalf("a hit rescanned %d times", misses)
	}
	e.Close()
	if r := p.refs.Load(); r != r0 {
		t.Fatalf("a hit leaked pack references: %d, was %d", r, r0)
	}
	if _, err := s.Locate(ctx, packfile.ID{0x42}); !errors.Is(err, packfile.ErrNotFound) || misses != 1 {
		t.Fatalf("a miss: %v after %d rescans, want ErrNotFound after 1", err, misses)
	}

	// a corrupt entry is not worth a rescan
	misses = 0
	bad := newPB()
	base := bad.base(packfile.Blob, []byte("base"))
	badID := packfile.ID{0xc1}
	addDelta(bad, badID, int64(bad.buf.Len()), []byte{4, 4}) // rel 0
	_ = base
	cdir := newObjects(t)
	installTrusted(t, cdir, bad)
	cs := mustOpen(t, cdir, trusted())
	if _, err := cs.Locate(ctx, badID); !errors.Is(err, packfile.ErrCorrupt) || misses != 0 {
		t.Fatalf("a corrupt entry: %v after %d rescans", err, misses)
	}

	// an object that appears between the miss and the rescan is found
	misses = 0
	gdir := newObjects(t)
	gs := mustOpen(t, gdir, Limits{})
	good := newPB()
	good.base(packfile.Blob, []byte("late"))
	afterMiss = func() { misses++; good.install(t, gdir) }
	e, err = gs.Locate(ctx, good.ids[0])
	if err != nil || misses != 1 {
		t.Fatalf("an object installed after the miss: %v after %d rescans", err, misses)
	}
	e.Close()

	// a corrupt one that appears there is reported, not called missing
	misses = 0
	hdir := newObjects(t)
	hs := mustOpen(t, hdir, trusted())
	afterMiss = func() { misses++; installTrusted(t, hdir, bad) }
	if _, err := hs.Locate(ctx, badID); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("a corrupt object installed after the miss: %v", err)
	}
}

func TestLocateRescanFailure(t *testing.T) {
	old := afterMiss
	defer func() { afterMiss = old }()
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	pdir := filepath.Join(dir, "pack")
	// A file in place of objects/pack fails the rescan on every platform; mode
	// 0 does not (Windows, root).
	misses := 0
	afterMiss = func() {
		misses++
		must(t, os.RemoveAll(pdir))
		must(t, os.WriteFile(pdir, nil, 0o644))
	}
	_, err := s.Locate(context.Background(), packfile.ID{0x42})
	if misses != 1 {
		t.Fatalf("%d rescans, want 1", misses)
	}
	if err == nil || errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("a rescan that fails reads as %v, want its own error", err)
	}
}

func TestLocateCancelled(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[0]) // warms the reverse index
	must(t, err)
	e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e, err := s.Locate(ctx, ids[0]); !errors.Is(err, context.Canceled) {
		if err == nil {
			e.Close()
		}
		t.Fatalf("Locate with a cancelled context = %v", err)
	}
	cold := mustOpen(t, dir, Limits{})
	noPanic(t, "cold ObjectAt", func() {
		if _, err := cold.ObjectAt(ctx, e.Pack, 12); !errors.Is(err, context.Canceled) {
			t.Errorf("ObjectAt that must build the reverse index, cancelled: %v", err)
		}
	})
}

func TestObjectAtMissingPack(t *testing.T) {
	dir, _, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	noPanic(t, "ObjectAt of a missing pack", func() {
		if _, err := s.ObjectAt(context.Background(), "pack-nothing", 12); !errors.Is(err, packfile.ErrNotFound) {
			t.Errorf("got %v", err)
		}
	})
}

func TestPackedEntryGuards(t *testing.T) {
	ctx := context.Background()
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	for _, c := range []struct {
		name string
		id   packfile.ID
		off  int64
	}{
		{"wrong offset", ids[0], 13},
		{"absent id", packfile.ID{0x42}, 12},
	} {
		_, err := s.packedEntry(ctx, p, c.off, c.id)
		if !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), "is not at offset") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if e, err := s.packedEntry(ctx, p, 12, ids[0]); err != nil {
		t.Errorf("the right offset is refused: %v", err)
	} else {
		e.Close()
	}

	// a reverse index that does not hold the offset is refused, not trusted
	s2 := mustOpen(t, dir, Limits{})
	p2 := s2.packs.Load().list[0]
	p2.rev.Store(&revIndex{})
	noPanic(t, "empty reverse index", func() {
		_, err := s2.packedEntry(ctx, p2, 12, ids[0])
		if !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), "not in the reverse index") {
			t.Errorf("got %v", err)
		}
	})
}

// The next entry starts at or inside this one's header: there is no room for
// data. One byte of data is room enough for Locate (VerifyCRC judges it).
func TestLocateEntryWithoutRoomForData(t *testing.T) {
	for _, c := range []struct {
		name  string
		delta int64
		data  int64 // 0: refused
	}{
		{"next entry inside the header", 1, 0},
		{"next entry right after the header", 2, 0},
		{"one byte of data", 3, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := newObjects(t)
			p := newPB()
			a := p.base(packfile.Blob, bytes.Repeat([]byte("x"), 20)) // a 2-byte header
			next := packfile.ID{0xee}
			p.ids = append(p.ids, next)
			p.offs = append(p.offs, a+c.delta)
			installTrusted(t, dir, p)
			s := mustOpen(t, dir, trusted())
			e, err := s.Locate(context.Background(), p.ids[0])
			if c.data == 0 {
				if err == nil {
					e.Close()
				}
				if !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), "no room") {
					t.Fatalf("got %v", err)
				}
				return
			}
			must(t, err)
			defer e.Close()
			if e.HeaderLen != 2 || e.DataLen != c.data {
				t.Fatalf("header %d data %d", e.HeaderLen, e.DataLen)
			}
		})
	}
}

func TestLocateOfsBase(t *testing.T) {
	dir := newObjects(t)
	p := newPB()
	base := p.base(packfile.Blob, []byte("base"))
	payload := []byte{4, 4}
	mk := func(id byte, rel uint64) packfile.ID {
		pid := packfile.ID{id}
		p.add(pid, encHeader(6, 2), encOfs(rel), zbytes(payload))
		return pid
	}
	here := func() int64 { return int64(p.buf.Len()) }
	zero := mk(0xd0, 0)
	beyond := mk(0xd1, uint64(here()-packHeader+1)) // one byte before the pack header
	exact := mk(0xd2, uint64(here()-base))          // the first entry, at 12
	hdr := mk(0xd3, uint64(here()-packHeader))      // base at 12: same as exact, by another name
	mid := mk(0xd4, uint64(here()-base-1))          // inside the first entry
	installTrusted(t, dir, p)
	s := mustOpen(t, dir, trusted())
	ctx := context.Background()
	for _, c := range []struct {
		name string
		id   packfile.ID
		want string
	}{
		{"zero", zero, "points 0 bytes back"},
		{"before the pack header", beyond, "outside the pack"},
		{"inside an entry", mid, "no object starts"},
	} {
		e, err := s.Locate(ctx, c.id)
		if err == nil {
			e.Close()
		}
		if !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	for _, id := range []packfile.ID{exact, hdr} {
		e, err := s.Locate(ctx, id)
		must(t, err)
		if e.BaseOffset != base || e.BaseID != p.ids[0] || e.ResultSize != 4 {
			t.Errorf("base at the start of the pack: %+v", e)
		}
		e.Close()
	}
}

func TestLocateDeltaHeaderBoundaries(t *testing.T) {
	big := func(n int, last byte) []byte { // n continuation bytes, then last
		return append(bytes.Repeat([]byte{0x80}, n), last)
	}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	cases := []struct {
		name    string
		payload []byte
		want    uint64
		err     error
		msg     string
	}{
		{"empty payload", nil, 0, packfile.ErrCorrupt, "delta payload of 0"},
		{"one byte payload", []byte{4}, 0, packfile.ErrCorrupt, "delta payload of 1"},
		{"two sizes", []byte{4, 7}, 7, nil, ""},
		{"second size missing", []byte{5, 0x80}, 0, packfile.ErrCorrupt, "truncated"},
		{"first size unfinished", []byte{0x80, 0x80, 0x80}, 0, packfile.ErrCorrupt, "truncated"},
		{"9-byte size", cat([]byte{1}, big(8, 0x01)), 1 << 56, nil, ""},
		{"10-byte size", cat([]byte{1}, big(9, 0x00)), 0, packfile.ErrLimit, "63 bits"},
		{"largest size", cat([]byte{1}, bytes.Repeat([]byte{0xff}, 8), []byte{0x7f}), 1<<63 - 1, nil, ""},
		{"first size of 10 bytes", cat(big(9, 0x00), []byte{1}), 0, packfile.ErrLimit, "63 bits"},
	}
	dir := newObjects(t)
	p := newPB()
	base := p.base(packfile.Blob, []byte("base"))
	ids := make([]packfile.ID, len(cases))
	for i, c := range cases {
		ids[i] = packfile.ID{byte(0xa0 + i)}
		addDelta(p, ids[i], base, c.payload)
	}
	// a stream that is not zlib at all
	junk := packfile.ID{0xb0}
	off := int64(p.buf.Len())
	p.add(junk, encHeader(6, 4), encOfs(uint64(off-base)), []byte("this is not a zlib stream"))
	installTrusted(t, dir, p)
	s := mustOpen(t, dir, trusted())
	ctx := context.Background()
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			noPanic(t, c.name, func() {
				e, err := s.Locate(ctx, ids[i])
				if c.err == nil {
					must(t, err)
					defer e.Close()
					if e.ResultSize != c.want {
						t.Errorf("ResultSize %d, want %d", e.ResultSize, c.want)
					}
					return
				}
				if err == nil {
					e.Close()
				}
				if !errors.Is(err, c.err) || !strings.Contains(err.Error(), c.msg) {
					t.Errorf("got %v, want %v containing %q", err, c.err, c.msg)
				}
			})
		})
	}
	t.Run("not zlib", func(t *testing.T) {
		noPanic(t, "junk", func() {
			e, err := s.Locate(ctx, junk)
			if err == nil {
				e.Close()
			}
			if !errors.Is(err, packfile.ErrCorrupt) {
				t.Errorf("got %v", err)
			}
		})
	})
}

func writeRawLoose(t *testing.T, dir string, id packfile.ID, raw []byte) {
	t.Helper()
	h := id.String()
	must(t, os.MkdirAll(filepath.Join(dir, h[:2]), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, h[:2], h[2:]), raw, 0o444))
}

func TestLocateLooseRefusals(t *testing.T) {
	dir := newObjects(t)
	zhdr := []byte{0x78, 0x9c}
	stored := bytes.Repeat([]byte{0, 0, 0, 0xff, 0xff}, 20000) // empty stored blocks: no output, 100 KB in
	cases := []struct {
		name string
		raw  []byte
		want error
		msg  string
	}{
		{"not zlib", []byte("not a zlib stream at all"), packfile.ErrCorrupt, ""},
		{"corrupt deflate", append(append([]byte(nil), zhdr...), 0xff, 0xff, 0xff, 0xff), packfile.ErrCorrupt, "loose object"},
		{"endless empty blocks", append(append([]byte(nil), zhdr...), stored...), packfile.ErrLimit, ""},
		{"unknown type", zbytes([]byte("frob 3\x00abc")), packfile.ErrCorrupt, "loose object type"},
	}
	ids := make([]packfile.ID, len(cases))
	for i, c := range cases {
		ids[i] = packfile.ID{byte(0x10 + i), 1, 2, 3}
		writeRawLoose(t, dir, ids[i], c.raw)
	}
	s := mustOpen(t, dir, Limits{})
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			noPanic(t, c.name, func() {
				e, err := s.Locate(context.Background(), ids[i])
				if err == nil {
					e.Close()
				}
				if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.msg) {
					t.Errorf("got %v, want %v containing %q", err, c.want, c.msg)
				}
				if c.want == packfile.ErrCorrupt && errors.Is(err, packfile.ErrLimit) {
					t.Errorf("a corrupt object is a limit refusal: %v", err)
				}
				if c.name == "corrupt deflate" && !strings.Contains(err.Error(), ids[i].String()) {
					t.Errorf("the error does not name the object: %v", err)
				}
			})
		})
	}
}

func TestRevIndexBuildAndLoadErrors(t *testing.T) {
	ctx := context.Background()
	// two objects at one offset: refused whoever asks
	dir := newObjects(t)
	pk := newPB()
	a := pk.base(packfile.Blob, []byte("a"))
	b := packfile.ID{0x01}
	pk.ids = append(pk.ids, b)
	pk.offs = append(pk.offs, a)
	installTrusted(t, dir, pk)
	s := mustOpen(t, dir, trusted())
	p := s.packs.Load().list[0]
	if _, err := buildRev(p.idx); !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), "two objects at offset") {
		t.Fatalf("buildRev over duplicate offsets: %v", err)
	}
	noPanic(t, "ObjectAt over duplicate offsets", func() {
		_, err := s.ObjectAt(ctx, p.name, a)
		if !errors.Is(err, packfile.ErrCorrupt) || errors.Is(err, packfile.ErrNotFound) {
			t.Errorf("ObjectAt over duplicate offsets: %v", err)
		}
	})

	// a .rev that cannot be opened as a file is an error, not "no .rev"
	hdir, ids, _ := handPack(t)
	must(t, os.Mkdir(lastPack+".rev", 0o755))
	hs := mustOpen(t, hdir, Limits{})
	noPanic(t, "a directory named .rev", func() {
		e, err := hs.Locate(ctx, ids[0])
		if err == nil {
			e.Close()
			t.Errorf("Locate over a .rev directory succeeded")
		}
	})

	// over budget is refused before the .rev is read
	bdir, bids, _ := handPack(t)
	must(t, os.WriteFile(lastPack+".rev", []byte("garbage"), 0o644))
	probe := mustOpen(t, bdir, Limits{})
	bs := mustOpen(t, bdir, Limits{MaxIdxTotalBytes: probe.idxTotal})
	noPanic(t, "over budget", func() {
		if _, err := bs.Locate(ctx, bids[0]); !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("Locate over budget with a garbage .rev = %v, want ErrLimit", err)
		}
		bp := bs.packs.Load().list[0]
		if _, err := bs.ObjectAt(ctx, bp.name, 12); !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("ObjectAt over budget = %v, want ErrLimit", err)
		}
	})
}

func TestRevTurn(t *testing.T) {
	dir, _, _ := handPack(t)
	probe := mustOpen(t, dir, Limits{})
	budget := probe.idxTotal
	cost := revBytes(4)

	s := mustOpen(t, dir, Limits{MaxIdxTotalBytes: budget + cost})
	p := s.packs.Load().list[0]
	turn, err := s.takeRevTurn(p) // fits exactly
	if err != nil || turn.wait != nil || turn.charged != cost || s.idxTotal != budget+cost || p.idxBytes != budget+cost {
		t.Fatalf("first turn: %+v %v idxTotal %d idxBytes %d (budget %d)", turn, err, s.idxTotal, p.idxBytes, budget+cost)
	}
	second, err := s.takeRevTurn(p)
	if err != nil || second.wait == nil || second.charged != 0 || s.idxTotal != budget+cost {
		t.Fatalf("second turn while the first is out: %+v %v idxTotal %d", second, err, s.idxTotal)
	}
	s.endRevTurn(p, turn, nil)
	select {
	case <-second.wait:
	default:
		t.Fatal("the end of a turn does not wake the calls that wait")
	}
	if s.idxTotal != budget || p.idxBytes != budget || p.revWait != nil {
		t.Fatalf("a failed turn left idxTotal %d idxBytes %d (want %d) revWait %v", s.idxTotal, p.idxBytes, budget, p.revWait)
	}

	turn, err = s.takeRevTurn(p)
	must(t, err)
	r := &revIndex{order: []uint32{0}}
	s.endRevTurn(p, turn, r)
	if p.rev.Load() != r || s.idxTotal != budget+cost || p.idxBytes != budget+cost {
		t.Fatalf("a turn that succeeded: published %v idxTotal %d idxBytes %d", p.rev.Load() == r, s.idxTotal, p.idxBytes)
	}
	late, err := s.takeRevTurn(p) // a call that looked just before it was published
	if err != nil || late.wait == nil || late.charged != 0 || s.idxTotal != budget+cost {
		t.Fatalf("turn on a published index: %+v %v idxTotal %d", late, err, s.idxTotal)
	}
	select {
	case <-late.wait:
	default:
		t.Fatal("a call waits for an index that is there")
	}

	full := mustOpen(t, dir, Limits{MaxIdxTotalBytes: budget + cost - 1})
	fp := full.packs.Load().list[0]
	if _, err := full.takeRevTurn(fp); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("turn past the budget: %v", err)
	}
	if fp.revWait != nil || full.idxTotal != budget || fp.idxBytes != budget {
		t.Fatalf("a refused turn left state: revWait %v idxTotal %d idxBytes %d", fp.revWait, full.idxTotal, fp.idxBytes)
	}
}

type flakyReader struct {
	data   []byte
	pos    int
	failAt int
	failed bool
	err    error
}

// Read fails once, when it reaches failAt, then goes on with the data.
func (f *flakyReader) Read(p []byte) (int, error) {
	limit := len(f.data)
	if !f.failed {
		if f.pos >= f.failAt {
			f.failed = true
			return 0, f.err
		}
		limit = f.failAt
	}
	if f.pos >= len(f.data) {
		return 0, io.EOF
	}
	n := copy(p, f.data[f.pos:limit])
	f.pos += n
	return n, nil
}

func TestParseRev(t *testing.T) {
	dir, _, _ := handPack(t)
	probe := mustOpen(t, dir, Limits{})
	p := probe.packs.Load().list[0]
	good, err := buildRev(p.idx)
	must(t, err)
	sum := p.idx.packSum
	ctx := context.Background()
	parse := func(ctx context.Context, file []byte) ([]uint32, error) {
		return parseRev(ctx, bytes.NewReader(file), int64(len(file)), p)
	}
	file := revFile(good, sum)
	got, err := parse(ctx, file)
	if err != nil || !equalU32(got, good) {
		t.Fatalf("a good file: %v %v", got, err)
	}

	n := uint32(len(good))
	order := func(f func(o []uint32)) []byte {
		o := append([]uint32(nil), good...)
		f(o)
		return revFile(o, sum)
	}
	bad := []struct {
		name string
		file []byte
		msg  string
	}{
		{"decreasing", order(func(o []uint32) { o[0], o[1] = o[1], o[0] }), "not in offset order"},
		{"equal", order(func(o []uint32) { o[1] = o[0] }), "not in offset order"},
		{"position n", order(func(o []uint32) { o[n-1] = n }), "out of range"},
		{"position n+1", order(func(o []uint32) { o[n-1] = n + 1 }), "out of range"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			noPanic(t, c.name, func() {
				_, err := parse(ctx, c.file)
				if !errors.Is(err, packfile.ErrCorrupt) || !strings.Contains(err.Error(), c.msg) {
					t.Errorf("got %v, want corrupt %q", err, c.msg)
				}
			})
		})
	}

	boom := errors.New("boom")
	for _, at := range []int{5, ridxHeader, ridxHeader + 6, ridxHeader + 4*int(n), ridxHeader + 4*int(n) + 7} {
		r := &flakyReader{data: file, failAt: at, err: boom}
		if _, err := parseRev(ctx, r, int64(len(file)), p); !errors.Is(err, boom) {
			t.Errorf("a read error at byte %d = %v", at, err)
		}
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := parse(cctx, file); !errors.Is(err, context.Canceled) {
		t.Errorf("parseRev with a cancelled context = %v", err)
	}
}

// An entry whose header does not parse is refused, whatever follows it.
func TestLocateBadEntryHeader(t *testing.T) {
	for _, kind := range []int{0, 5} {
		dir := newObjects(t)
		p := newPB()
		p.base(packfile.Blob, []byte("first"))
		bad := packfile.ID{0xba, byte(kind)}
		p.add(bad, encHeader(kind, 3), zbytes([]byte("abc")))
		p.base(packfile.Blob, []byte("after"))
		installTrusted(t, dir, p)
		s := mustOpen(t, dir, trusted())
		e, err := s.Locate(context.Background(), bad)
		if err == nil {
			e.Close()
		}
		if !errors.Is(err, packfile.ErrCorrupt) {
			t.Errorf("entry of type %d: %v, want ErrCorrupt", kind, err)
		}
	}
}

// A reverse index that is already built answers at once: it is not charged
// again, and it does not look at the context.
func TestRevIndexCached(t *testing.T) {
	dir, _, _ := handPack(t)
	probe := mustOpen(t, dir, Limits{})
	s := mustOpen(t, dir, Limits{MaxIdxTotalBytes: probe.idxTotal + revBytes(4)})
	p := s.packs.Load().list[0]
	first, err := s.revIndex(context.Background(), p)
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	again, err := s.revIndex(ctx, p)
	if err != nil || again != first {
		t.Fatalf("second revIndex = %p, %v; want %p", again, err, first)
	}
	again, err = s.revIndex(context.Background(), p)
	if err != nil || again != first {
		t.Fatalf("revIndex on a full budget = %p, %v; want the cached one", again, err)
	}
}
