package odb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// These tests pin each refusal to its own message, so that a refusal replaced
// by another one (or by none) is noticed.

func wantMsg(t *testing.T, name string, err error, is error, subs ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: accepted", name)
		return
	}
	if is != nil && !errors.Is(err, is) {
		t.Errorf("%s: %v, want %v", name, err, is)
	}
	for _, s := range subs {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%s: %q lacks %q", name, err, s)
		}
	}
}

func notRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads files whatever their mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod 000 does not deny reads on Windows")
	}
}

// swap replaces a sys call for the length of the test.
func swapStat(t *testing.T, f func(*os.File) (fs.FileInfo, error)) {
	old := sys.stat
	sys.stat = f
	t.Cleanup(func() { sys.stat = old })
}

func swapReadAt(t *testing.T, f func(*os.File, []byte, int64) (int, error)) {
	old := sys.readAt
	sys.readAt = f
	t.Cleanup(func() { sys.readAt = old })
}

func swapReadAll(t *testing.T, f func(io.Reader, int64) ([]byte, error)) {
	old := sys.readAll
	sys.readAll = f
	t.Cleanup(func() { sys.readAll = old })
}

func swapOpen(t *testing.T, f func(*os.Root, string) (*os.File, error)) {
	old := sys.open
	sys.open = f
	t.Cleanup(func() { sys.open = old })
}

// failNth returns a counter-driven failure: the k-th call (1-based) fails.
func failNth(k int) func() bool {
	n := 0
	return func() bool { n++; return n == k }
}

func TestParseIdxMessages(t *testing.T) {
	ids := []packfile.ID{{0x01}, {0x20}}
	offs := []int64{12, 20}
	good := buildIdx(ids, offs, make([]byte, 20))
	if _, err := parseIdx(good, 100); err != nil {
		t.Fatal(err)
	}
	tail := len(good) - idxTail
	insert := func(n int, fill byte) []byte {
		b := append([]byte(nil), good[:tail]...)
		b = append(b, bytes.Repeat([]byte{fill}, n)...)
		return append(b, good[tail:]...)
	}
	off32 := idxHeader + 24*len(ids)
	cases := []struct {
		name string
		data []byte
		size int64
		sub  string
	}{
		{"short", good[:100], 100, "shorter than"},
		{"fanout decreases", mutPkIdx(good, func(b []byte) { put32(b, 8+4*100, 0) }), 100, "fanout decreases"},
		{"cannot hold", mutPkIdx(good, func(b []byte) { put32(b, 8+4*255, 1000) }), 100, "cannot hold"},
		{"not whole", insert(3, 0), 100, "not a whole 8-byte"},
		{"too many large", insert(24, 0), 100, "large offsets for"},
		{"outside pack", good, 30, "outside the pack's entries"},
		{"large index out of range", mutPkIdx(good, func(b []byte) { put32(b, off32, 0x80000005) }), 100, "points at large offset"},
		{"large offset too big", func() []byte {
			b := insert(8, 0xff)
			put32(b, off32, 0x80000000)
			return b
		}(), 100, "does not fit 63 bits"},
	}
	for _, c := range cases {
		_, err := parseIdx(c.data, c.size)
		wantMsg(t, c.name, err, packfile.ErrCorrupt, c.sub)
	}
	// one large offset in range is fine
	b := insert(8, 0)
	put32(b, off32, 0x80000000)
	b[len(b)-idxTail-1] = 40
	if x, err := parseIdx(b, 100); err != nil || x.offset(0) != 40 {
		t.Errorf("large offset 40: %v", err)
	}
}

func TestInflateRefusals(t *testing.T) {
	ctx := context.Background()
	// a header that is not zlib, alternating with good reads, so that both the
	// fresh and the pooled inflater see the refusal
	dir := newObjects(t)
	body := []byte("good")
	gid := oid(packfile.Blob, body)
	writeLoose(t, dir, gid, looseRaw("blob", body))
	bid := packfile.ID{0xb1}
	h := bid.String()
	os.MkdirAll(filepath.Join(dir, h[:2]), 0o755)
	os.WriteFile(filepath.Join(dir, h[:2], h[2:]), []byte("this is not zlib data"), 0o644)
	s := mustOpen(t, dir, Limits{})
	for i := 0; i < 20; i++ {
		if _, err := readBlob(t, s, gid, 100); err != nil {
			t.Fatal(err)
		}
		_, err := readBlob(t, s, bid, 100)
		wantMsg(t, "bad zlib header", err, packfile.ErrCorrupt, "zlib header")
	}

	_, err := readExact(ctx, bytes.NewReader(nil), nil, 1<<31)
	wantMsg(t, "huge want", err, packfile.ErrLimit)

	z := zbytes(bytes.Repeat([]byte("xyz"), 100))
	run := func(z []byte, want uint64) error {
		in, err := newInflater(ctx, bytes.NewReader(z))
		if err != nil {
			t.Fatal(err)
		}
		defer in.release()
		_, err = readExact(ctx, in.zr, nil, want)
		return err
	}
	err = run(z[:len(z)/2], 300)
	wantMsg(t, "truncated", err, packfile.ErrCorrupt, "inflate:")
	if err != nil && strings.Contains(err.Error(), "no progress") {
		t.Errorf("truncated: %v", err)
	}
	bad := append([]byte(nil), z...)
	bad[len(bad)-1] ^= 1
	err = run(bad, 300)
	wantMsg(t, "bad adler32", err, packfile.ErrCorrupt, "inflate:")
	if err != nil && strings.Contains(err.Error(), "no progress") {
		t.Errorf("bad adler32: %v", err)
	}
	wantMsg(t, "short stream", run(z, 400), packfile.ErrCorrupt, "inflated to")
	wantMsg(t, "long stream", run(z, 299), packfile.ErrCorrupt, "past its declared")
	if err := run(z, 300); err != nil {
		t.Errorf("exact: %v", err)
	}

	// a reader that returns nothing, a thousand times, then ends
	_, err = readExact(ctx, &stall{n: 1000}, nil, 10)
	wantMsg(t, "stalled", err, packfile.ErrCorrupt, "no progress")
	// the same after the data is complete
	_, err = readExact(ctx, &stall{n: 1000, data: "abc"}, nil, 3)
	wantMsg(t, "stalled at the end", err, packfile.ErrCorrupt, "no progress")
	// the stream fails on the read after the last byte
	_, err = readExact(ctx, &stall{data: "abc", err: errors.New("boom")}, nil, 3)
	wantMsg(t, "failing after the data", err, packfile.ErrCorrupt, "inflate: boom")
}

// stall yields data once, then n empty reads, then io.EOF.
type stall struct {
	n    int
	data string
	err  error // returned in place of io.EOF
}

func (s *stall) Read(b []byte) (int, error) {
	if s.data != "" {
		n := copy(b, s.data)
		s.data = s.data[n:]
		return n, nil
	}
	if s.n > 0 {
		s.n--
		return 0, nil
	}
	if s.err != nil {
		return 0, s.err
	}
	return 0, io.EOF
}

func TestLooseRefusals(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		hdr, sub string
	}{
		{"blob 5", "no NUL"},
		{"blob\x00", "no space"},
		{"blorb 5\x00", "loose object type"},
		{"blob 05\x00", "loose object length"},
		{"blob \x00", "loose object length"},
		{"blob 5x\x00", "loose object length"},
		{"blob 12345678901\x00", "loose object length"},
		{"blob 2147483648\x00", "declares"},
	} {
		_, _, _, err := parseLooseHeader([]byte(c.hdr))
		wantMsg(t, c.hdr, err, nil, c.sub)
	}

	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	put := func(id packfile.ID, raw []byte) {
		h := id.String()
		os.MkdirAll(filepath.Join(dir, h[:2]), 0o755)
		if err := os.WriteFile(filepath.Join(dir, h[:2], h[2:]), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// the header ends where the stream turns invalid: stored block, then block type 3
	st := append([]byte{0x78, 0x01, 0x00, 7, 0, 0xf8, 0xff}, []byte("blob 5\x00")...)
	st = append(st, 0x07)
	id1 := packfile.ID{0xc1}
	put(id1, st)
	_, _, err := s.Read(ctx, id1, 100)
	wantMsg(t, "invalid block", err, packfile.ErrCorrupt, "loose object "+id1.String()+":")

	// an unknown type: Type refuses it too
	id2 := packfile.ID{0xc2}
	put(id2, zbytes(looseRaw("blorb", []byte("hello"))))
	_, _, err = s.Type(ctx, id2)
	wantMsg(t, "Type of a bad header", err, packfile.ErrCorrupt, "loose object type")
	_, ok, err := s.Type(ctx, id2)
	if ok || err == nil {
		t.Errorf("Type of a bad header: %v %v", ok, err)
	}

	// a stream shorter than its declared length
	id3 := packfile.ID{0xc3}
	put(id3, zbytes([]byte("blob 10\x00hello")))
	_, _, err = s.Read(ctx, id3, 100)
	wantMsg(t, "short body", err, packfile.ErrCorrupt, "inflated to")

	// a loose file that cannot be read
	notRoot(t)
	id4 := packfile.ID{0xc4}
	put(id4, zbytes(looseRaw("blob", []byte("x"))))
	h := id4.String()
	if err := os.Chmod(filepath.Join(dir, h[:2], h[2:]), 0); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Read(ctx, id4, 100)
	wantMsg(t, "mode 000", err, fs.ErrPermission)
	_, _, err = s.Type(ctx, id4)
	wantMsg(t, "Type, mode 000", err, fs.ErrPermission)
}

func TestLooseVanishes(t *testing.T) {
	dir := newObjects(t)
	body := []byte("here")
	id := oid(packfile.Blob, body)
	writeLoose(t, dir, id, looseRaw("blob", body))
	s := mustOpen(t, dir, Limits{})
	swapOpen(t, func(*os.Root, string) (*os.File, error) { return nil, &fs.PathError{Op: "open", Err: fs.ErrNotExist} })
	_, _, err := s.Read(context.Background(), id, 100)
	wantMsg(t, "vanished", err, packfile.ErrNotFound)
	if _, ok, err := s.Type(context.Background(), id); ok || err != nil {
		t.Errorf("Type of a vanished object: %v %v", ok, err)
	}
	swapOpen(t, func(*os.Root, string) (*os.File, error) { return nil, errors.New("boom") })
	_, _, err = s.Read(context.Background(), id, 100)
	wantMsg(t, "open fails", err, nil, "boom")
}

func TestOpenMessages(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o644)
	_, err := Open(f, Limits{})
	wantMsg(t, "file as dir", err, nil, "odb: ", "is not a directory")

	// objects/pack is a file
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "pack"), []byte("x"), 0o644)
	if s, err := Open(dir, Limits{}); err == nil {
		s.Close()
		t.Error("pack as a file accepted")
	}

	// no objects/pack at all
	dir = t.TempDir()
	s, err := Open(dir, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, _, err = s.Read(context.Background(), packfile.ID{1}, 10)
	wantMsg(t, "absent", err, packfile.ErrNotFound)
}

// onePack is a one-object pack and its idx.
func onePack() (pk, ix []byte) {
	p := newPB()
	p.base(packfile.Blob, []byte("one"))
	pk = p.bytes()
	return pk, buildIdx(p.ids, p.offs, pk[len(pk)-20:])
}

func TestOpenPackFailures(t *testing.T) {
	pk, ix := onePack()
	fresh := func() string {
		dir := newObjects(t)
		installRaw(t, dir, pk, ix)
		return dir
	}
	open := func(dir string, l Limits) error {
		s, err := Open(dir, l)
		if s != nil {
			s.Close()
		}
		return err
	}
	if err := open(fresh(), Limits{}); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")

	// stat of the pack, then of the idx
	for k, name := range []string{"pack stat", "idx stat"} {
		dir := fresh()
		fail := failNth(k + 1)
		swapStat(t, func(f *os.File) (fs.FileInfo, error) {
			if fail() {
				return nil, boom
			}
			return f.Stat()
		})
		wantMsg(t, name, open(dir, Limits{}), boom)
		swapStat(t, func(f *os.File) (fs.FileInfo, error) { return f.Stat() })
	}
	// the two reads of the pack: its header, its trailer
	for k, name := range []string{"pack header read", "pack trailer read"} {
		dir := fresh()
		fail := failNth(k + 1)
		swapReadAt(t, func(f *os.File, b []byte, off int64) (int, error) {
			if fail() {
				return 0, boom
			}
			return f.ReadAt(b, off)
		})
		wantMsg(t, name, open(dir, Limits{}), boom)
		swapReadAt(t, func(f *os.File, b []byte, off int64) (int, error) { return f.ReadAt(b, off) })
	}
	// the idx read
	dir := fresh()
	swapReadAll(t, func(io.Reader, int64) ([]byte, error) { return nil, boom })
	wantMsg(t, "idx read", open(dir, Limits{}), boom)
	swapReadAll(t, func(r io.Reader, _ int64) ([]byte, error) { return io.ReadAll(r) })
	// an idx that grows between the stat and the read
	swapReadAll(t, func(io.Reader, int64) ([]byte, error) { return make([]byte, 2001), nil })
	wantMsg(t, "idx grew", open(fresh(), Limits{MaxIdxBytes: 2000}), packfile.ErrLimit, "grew past")
	swapReadAll(t, func(r io.Reader, _ int64) ([]byte, error) { return io.ReadAll(r) })

	wantMsg(t, "idx bound", open(fresh(), Limits{MaxIdxBytes: 100}), packfile.ErrLimit, "bound is")
	wantMsg(t, "tiny pack", func() error {
		dir := newObjects(t)
		installRaw(t, dir, pk[:20], ix)
		return open(dir, Limits{})
	}(), packfile.ErrCorrupt, "smaller than")

	// a pack that is a directory, an idx that is a directory
	dir = newObjects(t)
	os.Mkdir(filepath.Join(dir, "pack", "pack-d.pack"), 0o755)
	os.WriteFile(filepath.Join(dir, "pack", "pack-d.idx"), ix, 0o644)
	wantMsg(t, "pack dir", open(dir, Limits{}), packfile.ErrCorrupt, "not a regular file")
	dir = newObjects(t)
	os.WriteFile(filepath.Join(dir, "pack", "pack-d.pack"), pk, 0o644)
	os.Mkdir(filepath.Join(dir, "pack", "pack-d.idx"), 0o755)
	wantMsg(t, "idx dir", open(dir, Limits{}), packfile.ErrCorrupt, "not a regular file")

	// unreadable files
	if os.Geteuid() != 0 && runtime.GOOS != "windows" {
		for _, ext := range []string{".pack", ".idx"} {
			dir := fresh()
			fs, _ := filepath.Glob(filepath.Join(dir, "pack", "*"+ext))
			if len(fs) != 1 {
				t.Fatal(fs)
			}
			os.Chmod(fs[0], 0)
			wantMsg(t, "mode 000 "+ext, open(dir, Limits{}), os.ErrPermission)
		}
	}
}

func TestNoRescanOnHit(t *testing.T) {
	dir := newObjects(t)
	p, _ := chainPack(2)
	p.install(t, dir)
	body := []byte("loose")
	lid := oid(packfile.Blob, body)
	writeLoose(t, dir, lid, looseRaw("blob", body))
	s := mustOpen(t, dir, Limits{})
	ctx := context.Background()
	gen := s.started.Load()
	for _, id := range []packfile.ID{p.ids[2], lid} {
		if _, ok, err := s.Type(ctx, id); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if _, err := readBlob(t, s, id, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if s.started.Load() != gen {
		t.Error("a hit rescanned")
	}
	if _, ok, _ := s.Type(ctx, packfile.ID{0x99}); ok {
		t.Fatal("found")
	}
	if s.started.Load() == gen {
		t.Error("a miss did not rescan")
	}
}

func TestPackInternals(t *testing.T) {
	// an OFS_DELTA offset that overflows
	b := append(encHeader(6, 10), bytes.Repeat([]byte{0xff}, 12)...)
	_, err := parseEntryHeader(b)
	wantMsg(t, "ofs overflow", err, packfile.ErrCorrupt, "overflows")

	dir := newObjects(t)
	p, _ := chainPack(3)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	pk := (*s.packs.Load())[0]
	_, err = pk.readHeader(pk.end())
	wantMsg(t, "header at the end", err, packfile.ErrCorrupt, "outside the pack")
	_, err = pk.readHeader(pk.end() + 5)
	wantMsg(t, "header past the end", err, packfile.ErrCorrupt, "outside the pack")
	if _, err := pk.readHeader(packHeader); err != nil {
		t.Fatal(err)
	}
	_, err = s.walk(context.Background(), &lease{}, pk, pk.end(), nil)
	wantMsg(t, "walk from the end", err, packfile.ErrCorrupt)

	// short reads
	boom := errors.New("boom")
	for _, c := range []struct {
		name string
		n    int
		err  error
		is   error
	}{
		{"zero bytes", 0, nil, io.ErrUnexpectedEOF},
		{"eof", 0, io.EOF, io.ErrUnexpectedEOF},
		{"one byte", 1, nil, io.ErrUnexpectedEOF},
		{"error", 0, boom, boom},
	} {
		swapReadAt(t, func(f *os.File, b []byte, off int64) (int, error) { return c.n, c.err })
		_, err := pk.readHeader(packHeader)
		wantMsg(t, c.name, err, c.is)
	}
	swapReadAt(t, func(f *os.File, b []byte, off int64) (int, error) { return f.ReadAt(b, off) })

	// the walk stops at the repeat, with the two entries seen
	cd := newObjects(t)
	idA, idB := packfile.ID{0x11}, packfile.ID{0x22}
	q := newPB()
	d := insertDelta(3, []byte("abc"))
	q.add(idA, encHeader(7, uint64(len(d))), idB[:], zbytes(d))
	q.add(idB, encHeader(7, uint64(len(d))), idA[:], zbytes(d))
	q.install(t, cd)
	cs := mustOpen(t, cd, Limits{})
	cl := &lease{}
	defer cl.release()
	cp, off, ok := cs.findPacked(cl, idA)
	if !ok {
		t.Fatal("A not found")
	}
	c, err := cs.walk(context.Background(), cl, cp, off, nil)
	wantMsg(t, "cycle", err, packfile.ErrCorrupt, "loops back")
	if len(c.steps) != 2 {
		t.Errorf("cycle seen after %d steps, want 2", len(c.steps))
	}
}

// A walk returns every entry from the object asked for down to the one that is
// not a delta, that one included; for an object stored whole it is the only one.
func TestWalkEndsAtTheBase(t *testing.T) {
	dir := newObjects(t)
	p, _ := chainPack(3)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	pk := (*s.packs.Load())[0]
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

func TestInflateBudgetBoundaries(t *testing.T) {
	ctx := context.Background()
	// a base entry: its size is charged
	dir := newObjects(t)
	body := bytes.Repeat([]byte("0123456789"), 30)
	p := newPB()
	p.base(packfile.Blob, body)
	p.install(t, dir)
	read := func(dir string, id packfile.ID, left int) error {
		_, _, err := mustOpen(t, dir, Limits{MaxInflateBytes: int64(left)}).Read(ctx, id, 1<<20)
		return err
	}
	if err := read(dir, p.ids[0], len(body)); err != nil {
		t.Errorf("budget = size: %v", err)
	}
	wantMsg(t, "budget = size-1", read(dir, p.ids[0], len(body)-1), packfile.ErrLimit)

	// a delta: the inflate budget is the base plus the delta payload, exactly;
	// the delta's result is charged to the work budget, exactly
	dir = newObjects(t)
	next := append(append([]byte(nil), body...), '!')
	q := newPB()
	off := q.base(packfile.Blob, body)
	q.ofs(packfile.Blob, off, len(body), next)
	q.install(t, dir)
	total := len(body) + len(insertDelta(len(body), next))
	if err := read(dir, q.ids[1], total); err != nil {
		t.Errorf("chain budget exact: %v", err)
	}
	wantMsg(t, "chain budget -1", read(dir, q.ids[1], total-1), packfile.ErrLimit, "inflate")
	work := func(n int) error {
		_, _, err := mustOpen(t, dir, Limits{MaxDeltaWork: int64(n)}).Read(ctx, q.ids[1], 1<<20)
		return err
	}
	if err := work(len(next)); err != nil {
		t.Errorf("work budget exact: %v", err)
	}
	wantMsg(t, "work budget -1", work(len(next)-1), packfile.ErrLimit, "apply deltas")
}

func TestLooseBaseOfRefDelta(t *testing.T) {
	ctx := context.Background()
	mk := func(raw []byte) (*Store, packfile.ID) {
		dir := newObjects(t)
		base := oid(packfile.Blob, []byte("base"))
		h := base.String()
		os.MkdirAll(filepath.Join(dir, h[:2]), 0o755)
		os.WriteFile(filepath.Join(dir, h[:2], h[2:]), raw, 0o644)
		q := newPB()
		q.ref(packfile.Blob, base, 4, []byte("base!"))
		q.install(t, dir)
		return mustOpen(t, dir, Limits{}), q.ids[0]
	}
	// not zlib
	s, id := mk([]byte("garbage"))
	_, _, err := s.Type(ctx, id)
	wantMsg(t, "Type, garbage base", err, packfile.ErrCorrupt)
	_, _, err = s.Read(ctx, id, 100)
	wantMsg(t, "Read, garbage base", err, packfile.ErrCorrupt, "zlib header")
	// a bad type
	s, id = mk(zbytes(looseRaw("blorb", []byte("base"))))
	_, _, err = s.Type(ctx, id)
	wantMsg(t, "Type, bad base type", err, packfile.ErrCorrupt, "loose object type")
	// the wrong content
	s, id = mk(zbytes(looseRaw("blob", []byte("bose"))))
	_, _, err = s.Read(ctx, id, 100)
	wantMsg(t, "Read, wrong base", err, packfile.ErrCorrupt, "hashes to")
	// a base bigger than max
	s, id = mk(zbytes(looseRaw("blob", []byte("base"))))
	if _, d, err := s.Read(ctx, id, 100); err != nil || string(d) != "base!" {
		t.Errorf("good loose base: %q %v", d, err)
	}
	_, _, err = s.Read(ctx, id, 4)
	wantMsg(t, "result above max", err, packfile.ErrLimit)
}

// oneShot cancels at exactly its at-th Err call, and counts the calls.
type oneShot struct {
	context.Context
	at, n int
}

func (c *oneShot) Err() error {
	c.n++
	if c.n == c.at {
		return context.Canceled
	}
	return nil
}

func TestCancelAtEveryCheck(t *testing.T) {
	dir := newObjects(t)
	p, contents := chainPack(4)
	// a REF_DELTA over a loose base as well
	body := []byte("loose base")
	lid := oid(packfile.Blob, body)
	writeLoose(t, dir, lid, looseRaw("blob", body))
	p.ref(packfile.Blob, lid, len(body), []byte("loose base!"))
	rid := p.ids[len(p.ids)-1]
	p.install(t, dir)
	_ = contents
	// A call must make the same checks each time it is repeated here. One that
	// fills the delta base cache would not, so the chain is read once with no
	// cache, down to its base, and once from a cache that already holds it.
	t.Run("no cache", func(t *testing.T) {
		cancelAtEveryCheck(t, mustOpen(t, dir, Limits{NoDeltaCache: true}), p, lid, rid)
	})
	t.Run("warm cache", func(t *testing.T) {
		s := mustOpen(t, dir, Limits{})
		if _, _, err := s.Read(context.Background(), p.ids[4], 1<<20); err != nil {
			t.Fatal(err)
		}
		cancelAtEveryCheck(t, s, p, lid, rid)
	})
}

// cancelAtEveryCheck cancels each call at every check it makes of its context.
func cancelAtEveryCheck(t *testing.T, s *Store, p *pb, lid, rid packfile.ID) {
	absent := packfile.ID{0xab}

	type call func(ctx context.Context) error
	reads := func(id packfile.ID) call {
		return func(ctx context.Context) error { _, _, err := s.Read(ctx, id, 1<<20); return err }
	}
	types := func(id packfile.ID) call {
		return func(ctx context.Context) error { _, _, err := s.Type(ctx, id); return err }
	}
	for name, f := range map[string]call{
		"read chain":  reads(p.ids[4]),
		"read ref":    reads(rid),
		"read loose":  reads(lid),
		"read absent": reads(absent),
		"type chain":  types(p.ids[4]),
		"type ref":    types(rid),
		"type loose":  types(lid),
		"type absent": types(absent),
	} {
		clean := &oneShot{Context: context.Background()}
		err := f(clean)
		if name != "read absent" && name != "type absent" && err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if clean.n == 0 {
			t.Fatalf("%s: the context was never asked", name)
		}
		for k := 1; k <= clean.n; k++ {
			if err := f(&oneShot{Context: context.Background(), at: k}); !errors.Is(err, context.Canceled) {
				t.Errorf("%s: cancelled at check %d of %d: %v", name, k, clean.n, err)
			}
		}
	}
}
