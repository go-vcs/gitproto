package packfile

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync/atomic"
	"time"
	"unsafe"
)

// Result describes an indexed pack.
type Result struct {
	// PackPath and IdxPath are the final files, "pack-<checksum>.pack" and
	// ".idx" in the directory given to Index.
	PackPath, IdxPath string
	// Checksum is the pack's SHA-1 trailer (it names the files).
	Checksum ID
	// Objects is the number of objects in the final pack (the announced
	// count plus the thin bases appended).
	Objects int
	// Appended is the number of thin-pack bases appended from the store.
	Appended int
	// Bases are the ids of those appended bases: objects of the store, not of
	// the push.
	Bases []ID
	// Types maps every object of the pack to its type.
	Types map[ID]Type
	// Links are the references of the pack's objects, collected for a
	// connectivity check (not yet provided by this package).
	Links []Link
	// Bytes is the size of the pack stream that was read.
	Bytes int64

	// ix is the indexer that made the Result: its tables, and the budget and
	// deadline of the push, which Walk and the connectivity checks draw on.
	// There is no way to make a Result with a budget of its own.
	ix *indexer
	// busy is set while Walk or a connectivity check uses the budget and the
	// tables: a Result is not for concurrent use, and a second use at the
	// same time is refused (ErrBusy) rather than allowed to share the account
	// unsynchronised.
	busy atomic.Bool
}

// Has reports whether id is an object of the pack.
func (r *Result) Has(id ID) bool { _, ok := r.Types[id]; return ok }

type entry struct {
	off      int64 // offset of the entry header in the pack
	dataOff  int64 // offset of the compressed data
	crc      uint32
	size     int32 // inflated size (the delta payload's, for a delta)
	rsize    int32 // delta result size
	baseIdx  int32 // OFS_DELTA: index of the base entry
	firstOfs int32 // index+1 of the first OFS_DELTA whose base is this entry
	nextOfs  int32 // index+1 of the next OFS_DELTA of the same base
	typ      Type  // the object type; for a delta, set when resolved
	delta    uint8 // 0, typeOfsDelta or typeRefDelta
	done     bool  // id known
	absent   bool  // REF_DELTA: its base is in neither the pack nor the store
	dupBase  bool  // built by a delta what an appended thin base already is (see register)
	stType   Type  // the type the store holds this object as, 0 if it does not
	baseID   ID    // REF_DELTA: the base
	id       ID
}

const (
	entryBytes = int64(unsafe.Sizeof(entry{}))
	linkBytes  = int64(unsafe.Sizeof(Link{}))
	// perEntryReserve is what each entry costs at the end, charged as the
	// entry is read so that a pack too large for finish is refused before the
	// work: the sort order (4), the idx (28) and the Types map (measured at
	// 40 to 57 bytes per entry, rounded up).
	perEntryReserve = 4 + 28 + 64
	// compressorBytes is what the deflater that writes a thin base holds.
	compressorBytes = 1 << 20
)

type indexer struct {
	ctx  context.Context
	lim  Limits
	st   Store
	f    packFile
	b    *budget
	ents []entry
	ids  idTable
	refs []int32 // the REF_DELTA entries; sorted by base id once pass one ends

	declared int64 // the sum of the delta results the headers announce
	reserved int64 // charged for finish, per entry
	links    []Link
	scratch  []byte  // an object being checked; its capacity is charged
	stack    []frame // the resolver's explicit stack; its capacity is charged

	// deadline is when the push ends: Index's start plus Limits.Timeout (or
	// the caller's own deadline when it is sooner). Result.Walk and the
	// connectivity checks run under it.
	deadline time.Time

	visit func(id ID, t Type, data []byte) error // Result.Objects replay only
	// visitDup, set with visit by the collision belt only, is given the entry
	// (and content) of a delta that rebuilds an appended thin base.
	visitDup func(k int32, t Type, data []byte) error

	zr       io.ReadCloser
	br       *bufio.Reader // pass two's reader of the pack file
	trailer  []byte
	nOrig    int32 // the entries before this index were in the received pack; the rest are appended bases (0: none yet)
	appendAt int64 // where thin bases are appended: the end of the received entries
	appended int
	bases    []ID

	hooks *testHooks
}

// testHooks are the seams the tests use to watch Index from outside.
type testHooks struct {
	// inflate wraps every zlib reader: an independent counter of the bytes
	// really inflated.
	inflate func(io.Reader) io.Reader
	// budget receives the call's budget when it is made.
	budget func(*budget)
	// alive is asked at every check of the context, and may refuse it.
	alive func() error
	// delta receives the size of every delta result the moment it is produced:
	// an independent counter of the bytes charged to chDelta.
	delta func(n int)
}

// Index reads a pack from src, verifies it, resolves its deltas (completing a
// thin pack from st, which may be nil when no thin pack is expected) and
// writes pack-<checksum>.pack and .idx into dir, which must exist and should
// be the caller's quarantine: nothing is written elsewhere. On error nothing
// is left in dir. src is read up to and including the pack trailer and no
// further, but it is read in buffered chunks: the pack must be the last thing
// in the stream.
//
// One budget, made here and charged in bytes before every allocation and every
// inflate, bounds the call: MaxLiveBytes bounds what is held in memory at once
// (the tables of entries, ids and links, the scratch buffer, the delta
// streams, results and bases; a fixed overhead of under a MiB for the stream
// buffer and the inflater is on top) and MaxTotalBytes bounds the work (every
// byte inflated in either pass, delta streams included, every delta result
// produced and every thin base read). The announced object count, every size,
// the chain depth, the stream length and the elapsed time are bounded too; a
// pack that exceeds one is refused with an error wrapping ErrLimit. A pack
// that is not a valid, complete pack is refused with ErrCorrupt or
// ErrMissingBase.
//
// The timeout and the context end a read of src that blocks, as far as src
// allows: a src with SetReadDeadline (a net.Conn) keeps the caller's read
// deadline, which is never touched while the context lives (an idle deadline
// of the caller's is an idle deadline of the call) and is what it was when
// Index returns; when the context ends the deadline is moved to the past to
// wake a blocked read, and cleared when Index returns (the caller's cannot be
// read back, and that call has failed: re-arm yours); otherwise a src with Close (an io.PipeReader, a file) is CLOSED when
// the context ends; a plain io.Reader cannot be interrupted, so it is only
// checked between reads, and a Read that never returns never lets Index
// return. Index starts no goroutine of its own that outlives it.
func Index(ctx context.Context, src io.Reader, dir string, st Store, lim Limits) (res *Result, err error) {
	return indexWith(ctx, src, dir, st, lim, nil)
}

func indexWith(ctx context.Context, src io.Reader, dir string, st Store, lim Limits, hooks *testHooks) (res *Result, err error) {
	if err := lim.Validate(); err != nil {
		return nil, err
	}
	lim = lim.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()

	f, err := openTemp(dir, "tmp-pack-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	ix := &indexer{ctx: ctx, lim: lim, st: st, f: f, b: newBudget(lim), hooks: hooks}
	ix.deadline, _ = ctx.Deadline() // always set: Timeout was applied above
	if hooks != nil && hooks.budget != nil {
		hooks.budget(ix.b)
	}
	sum := sha1.New()
	csrc, undo := withContext(ctx, src)
	defer undo()
	s := newStream(csrc, f, sum, lim.MaxPackBytes)
	ix.b.recv = &s.read
	// The received stream is the first charge against MaxQuarantineBytes (the
	// thin bases appended later are the rest), made by the stream itself before
	// each write to the quarantine file.
	s.charge = ix.b.chargeDisk
	if err := ix.readPack(s, sum); err != nil {
		return nil, err
	}
	// Pass one is over: its scratch buffer is released.
	ix.releaseScratch()
	want := ID{}
	copy(want[:], ix.trailer)
	sort.Slice(ix.refs, func(a, b int) bool {
		return bytes.Compare(ix.ents[ix.refs[a]].baseID[:], ix.ents[ix.refs[b]].baseID[:]) < 0
	})
	if err := ix.resolve(); err != nil {
		return nil, err
	}
	if err := ix.compareWithStore(); err != nil {
		return nil, err
	}
	// The checks between objects do not see a deadline that passed while the
	// last object was being read or checked: this one reports it. It asks the
	// context, whose timer can fire a little after the deadline, so a pack that
	// is done in that gap still goes on to finish.
	if err := ix.aliveCheck(); err != nil {
		return nil, err
	}
	res, err = ix.finish(dir, s.read, want)
	if err != nil {
		return nil, err
	}
	// The deadline may have passed inside finish (a sync, a rename, the idx
	// write): the files are in place by now, so once the context reports it they
	// are taken out again, as on every other error. The gap above is here too.
	if err := ix.aliveCheck(); err != nil {
		os.Remove(res.PackPath)
		os.Remove(res.IdxPath)
		return nil, err
	}
	return res, nil
}

func (ix *indexer) releaseScratch() {
	ix.b.releaseLive(int64(cap(ix.scratch)))
	ix.scratch = nil
}

// growScratch makes the scratch buffer hold size bytes. The new buffer is
// charged whole while the old one still is, then the old one is released.
func (ix *indexer) growScratch(size int) error {
	if size <= cap(ix.scratch) {
		return nil
	}
	if err := ix.b.chargeLive(int64(size)); err != nil {
		return err
	}
	ix.b.releaseLive(int64(cap(ix.scratch)))
	ix.scratch = make([]byte, 0, size) // exact: no append doubling
	return nil
}

// headroom is the most one more allocation or inflate may take: what is left
// of both budgets, and of MaxObjectBytes.
func (ix *indexer) headroom() int {
	return int(min(int64(ix.lim.MaxObjectBytes), ix.b.liveLimit()-ix.b.live, ix.b.inflLimit()-ix.b.inflated))
}

// readStore reads an object of the store, asking for no more than the budgets
// leave: the store does not hold more than that to answer.
func (ix *indexer) readStore(id ID) (Type, []byte, error) {
	room := ix.headroom()
	if room < 0 {
		return 0, nil, limitErr("object %s: no bytes left in the budget", id)
	}
	typ, data, err := ix.st.Read(ix.ctx, id, room)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return 0, nil, err
		}
		if cerr := ctxError(ix.ctx); cerr != nil {
			return 0, nil, cerr
		}
		if room < ix.lim.MaxObjectBytes {
			// The store may have refused because the object is larger than
			// room, or failed for its own reason: both are reported, and the
			// caller's own error stays reachable with errors.Is.
			return 0, nil, fmt.Errorf("%w: object %s: %w, with %d bytes left in the budget", ErrLimit, id, err, max(room, 0))
		}
		return 0, nil, err
	}
	// The store was asked for no more than room and must not return more: an
	// answer past it is refused before it is charged or kept.
	if len(data) > room {
		return 0, nil, limitErr("object %s: the store returned %d bytes, %d were left in the budget", id, len(data), room)
	}
	if err := ix.b.chargeWork(chStore, int64(len(data))); err != nil {
		return 0, nil, err
	}
	if err := ix.b.chargeLive(int64(len(data))); err != nil {
		return 0, nil, err
	}
	return typ, data, nil
}

// compareWithStore refuses a pack object whose id the store already holds with
// different content: SHA-1 collision attacks are detected on the input (SHA-1DC)
// and this is the belt to those braces, the check git performs when it writes
// an object that exists ("SHA1 COLLISION FOUND"). It asks the store about each
// received object and replays the ones it has.
func (ix *indexer) compareWithStore() error {
	if ix.st == nil {
		return nil
	}
	n := len(ix.ents) - ix.appended
	any := false
	for i := 0; i < n; i++ {
		if err := ix.aliveCheck(); err != nil {
			return err
		}
		t, ok, err := ix.st.Type(ix.ctx, ix.ents[i].id)
		if err != nil {
			if cerr := ctxError(ix.ctx); cerr != nil {
				return cerr
			}
			return err
		}
		if ok {
			ix.ents[i].stType = t
			any = true
		}
	}
	if !any {
		return nil
	}
	v := *ix // the replay shares the budget: its work is this call's work
	v.zr = nil
	v.stack = nil // its own stack, charged and released by replay
	cmp := ix.compareStored
	same := func(id ID, t Type, data []byte) error {
		i, ok := ix.ids.get(ix.ents, id)
		if !ok || ix.ents[i].stType == 0 {
			return nil
		}
		return cmp(id, ix.ents[i].stType, t, data)
	}
	// A delta of the pack that rebuilds an appended thin base is not in the id
	// table (see register): its own content is compared with the store's too.
	v.visitDup = ix.compareEntry
	v.visit = same
	return v.replay(same)
}

// compareEntry compares data of type t, the content a delta rebuilt for entry
// k, with the store's object of that entry, when the store holds one.
func (ix *indexer) compareEntry(k int32, t Type, data []byte) error {
	if ix.ents[k].stType == 0 {
		return nil
	}
	return ix.compareStored(ix.ents[k].id, ix.ents[k].stType, t, data)
}

// compareStored reads object id from the store (charged) and refuses data of
// type t if it is not what the store holds, whose type is pt.
func (ix *indexer) compareStored(id ID, pt Type, t Type, data []byte) error {
	st, sd, err := ix.readStore(id)
	if err != nil {
		return err
	}
	defer ix.b.releaseLive(int64(len(sd)))
	if pt != t || st != t || !bytes.Equal(sd, data) {
		return fmt.Errorf("%w: object %s differs from the one in the store", ErrCollision, id)
	}
	return nil
}

// collisionAt is asked when a delta cannot be applied to the content of entry
// i: a content that is not the store's own under the same id (a collision) is
// the better verdict, and does not depend on which of two bases was resolved
// first. It returns nil when the store has no such object, or cannot say.
func (ix *indexer) collisionAt(i int32, t Type, data []byte) error {
	if ix.st == nil || ix.visit != nil {
		return nil
	}
	id := ix.ents[i].id
	pt, ok, err := ix.st.Type(ix.ctx, id)
	if err != nil || !ok {
		return nil
	}
	if err := ix.compareStored(id, pt, t, data); errors.Is(err, ErrCollision) {
		return err
	}
	return nil
}

// aliveCheck is called between objects.
func (ix *indexer) aliveCheck() error {
	if ix.hooks != nil && ix.hooks.alive != nil {
		if err := ix.hooks.alive(); err != nil {
			return err
		}
	}
	return ctxError(ix.ctx)
}

func (ix *indexer) inflater(r io.Reader) (io.Reader, error) {
	var zr io.Reader
	if ix.zr == nil {
		z, err := zlib.NewReader(r)
		if err != nil {
			return nil, zlibHeaderErr(err)
		}
		ix.zr = z
		zr = z
	} else {
		// A failed Reset leaves its error in the reader, and the first read
		// returns it, to be classified like any other inflate failure.
		_ = ix.zr.(zlib.Resetter).Reset(r, nil)
		zr = ix.zr
	}
	if ix.hooks != nil && ix.hooks.inflate != nil {
		zr = ix.hooks.inflate(zr)
	}
	return zr, nil
}

// zlibHeaderErr: a bad or truncated header is a corrupt pack; any other error
// is the source's own (a read that failed) and is returned as it is, so the
// caller can tell a broken pack from a broken connection.
func zlibHeaderErr(err error) error {
	if errors.Is(err, zlib.ErrHeader) || errors.Is(err, zlib.ErrDictionary) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return corrupt("zlib header: %v", err)
	}
	return err
}

// inflateExact reads exactly size bytes from zr into w and requires the
// stream to end there (which also verifies zlib's checksum): an entry that
// inflates to more or less than announced is refused, so a zlib bomb costs at
// most the announced, already charged, size.
func inflateExact(zr io.Reader, size int, w io.Writer) error {
	n, err := io.CopyN(w, zr, int64(size))
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return corrupt("entry inflates to %d bytes, announced %d", n, size)
		}
		return wrapInflate(err)
	}
	var one [1]byte
	m, err := zr.Read(one[:])
	if m > 0 {
		return corrupt("entry inflates to more than the announced %d bytes", size)
	}
	if err != io.EOF {
		return wrapInflate(err)
	}
	return nil
}

func wrapInflate(err error) error {
	if errors.Is(err, ErrLimit) || errors.Is(err, context.Canceled) {
		return err
	}
	var pe interface{ Timeout() bool }
	if errors.As(err, &pe) {
		return err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return corrupt("pack truncated inside an entry")
	}
	var fe flate.CorruptInputError
	if errors.As(err, &fe) || errors.Is(err, zlib.ErrChecksum) || errors.Is(err, zlib.ErrHeader) || errors.Is(err, zlib.ErrDictionary) {
		return corrupt("zlib: %v", err)
	}
	// Anything else is the source's or the file's own failure, not the pack's.
	return err
}

// aliveReader asks alive every scanSlice bytes read through it, so an inflate
// that outlasts the deadline stops with its error.
type aliveReader struct {
	r     io.Reader
	alive func() error
	n     int
}

func (a *aliveReader) Read(p []byte) (int, error) {
	if a.n >= scanSlice {
		a.n = 0
		if err := a.alive(); err != nil {
			return 0, err
		}
	}
	n, err := a.r.Read(p)
	a.n += n
	return n, err
}

type sliceWriter struct{ b []byte }

func (w *sliceWriter) Write(p []byte) (int, error) { w.b = append(w.b, p...); return len(p), nil }

func (ix *indexer) readPack(s *stream, sum hash.Hash) error {
	var hdr [12]byte
	if _, err := io.ReadFull(s, hdr[:]); err != nil {
		return corruptEOF(err, "pack header")
	}
	if string(hdr[:4]) != "PACK" {
		return corrupt("bad signature")
	}
	if v := binary.BigEndian.Uint32(hdr[4:8]); v != 2 && v != 3 {
		return corrupt("unsupported pack version %d", v)
	}
	count := binary.BigEndian.Uint32(hdr[8:])
	if int64(count) > int64(ix.lim.MaxObjects) {
		return limitErr("pack announces %d objects, the limit is %d", count, ix.lim.MaxObjects)
	}
	for i := uint32(0); i < count; i++ {
		if err := ix.aliveCheck(); err != nil {
			return err
		}
		if err := ix.readEntry(s); err != nil {
			return err
		}
	}
	s.flush()
	ix.trailer = sum.Sum(nil)
	var tr [sha1.Size]byte
	if _, err := io.ReadFull(s, tr[:]); err != nil {
		return corruptEOF(err, "pack trailer")
	}
	s.flush()
	s.drain()
	if s.err != nil {
		return s.err
	}
	if !bytes.Equal(tr[:], ix.trailer) {
		return corrupt("pack checksum mismatch")
	}
	return nil
}

func corruptEOF(err error, what string) error {
	if errors.Is(err, io.ErrUnexpectedEOF) || err == io.EOF {
		return corrupt("pack truncated in %s", what)
	}
	return err
}

func (ix *indexer) readEntry(s *stream) error {
	s.beginEntry()
	off := s.read
	c, err := s.ReadByte()
	if err != nil {
		return corruptEOF(err, "an entry header")
	}
	typ := (c >> 4) & 7
	size := uint64(c & 15)
	for shift := uint(4); c&0x80 != 0; shift += 7 {
		if shift > 32 {
			return corrupt("entry size varint too long")
		}
		if c, err = s.ReadByte(); err != nil {
			return corruptEOF(err, "an entry header")
		}
		size |= uint64(c&0x7f) << shift
	}
	if size > uint64(ix.lim.MaxObjectBytes) {
		return limitErr("entry of %d bytes, the limit is %d", size, ix.lim.MaxObjectBytes)
	}
	// The entry's row, and what finish will need for it, are charged before
	// anything of the entry is read.
	if ix.ents, err = growTo(ix.b, ix.ents, len(ix.ents)+1); err != nil {
		return err
	}
	if err := ix.b.chargeLive(perEntryReserve); err != nil {
		return err
	}
	ix.reserved += perEntryReserve
	e := entry{off: off, size: int32(size)}
	switch typ {
	case byte(Commit), byte(Tree), byte(Blob), byte(Tag):
		e.typ = Type(typ)
	case typeOfsDelta:
		e.delta = typeOfsDelta
		d, err := readOfs(s)
		if err != nil {
			return err
		}
		if d <= 0 || d > off-12 {
			return corrupt("OFS_DELTA base offset outside the pack")
		}
		bi := ix.findOffset(off - d)
		if bi < 0 {
			return corrupt("OFS_DELTA base is not the start of an object")
		}
		e.baseIdx = int32(bi)
	case typeRefDelta:
		e.delta = typeRefDelta
		if _, err := io.ReadFull(s, e.baseID[:]); err != nil {
			return corruptEOF(err, "an entry header")
		}
	default:
		return corrupt("invalid entry type %d", typ)
	}
	e.dataOff = s.read
	zr, err := ix.inflater(s)
	if err != nil {
		return corruptEOF(err, "an entry")
	}
	if e.delta != 0 {
		if err := ix.readDeltaHead(zr, &e); err != nil {
			return err
		}
	} else if err := ix.hashEntry(zr, &e); err != nil {
		return err
	}
	e.crc = s.endEntry()
	// A failure of the source is sticky in s and reported by drain.
	idx := int32(len(ix.ents))
	if e.delta == typeOfsDelta {
		b := &ix.ents[e.baseIdx]
		e.nextOfs, b.firstOfs = b.firstOfs, idx+1
	} else if e.delta == typeRefDelta {
		if ix.refs, err = growTo(ix.b, ix.refs, len(ix.refs)+1); err != nil {
			return err
		}
		ix.refs = append(ix.refs, idx)
	}
	ix.ents = append(ix.ents, e)
	if e.delta == 0 {
		_, err := ix.register(idx)
		return err
	}
	return nil
}

// register records the id of resolved entry idx; a duplicate is refused.
//
// One duplicate is not refused: a delta of the pack that builds an object the
// completion of the thin pack already appended as a base (the store holds both,
// and which comes first depends on the order of their ids, so refusing it made
// the verdict depend on that order). skip is then true: the entry is done, it
// is not in the id table (the appended base is), and its own dependents were
// resolved from the appended copy, so the caller does not walk them again.
// git's index-pack keeps both copies in the pack as well; the idx lists both.
func (ix *indexer) register(idx int32) (skip bool, err error) {
	dup, err := ix.ids.put(ix.b, ix.ents, idx)
	if err != nil {
		return false, err
	}
	if dup {
		if j, ok := ix.ids.get(ix.ents, ix.ents[idx].id); ok && ix.nOrig > 0 && j >= ix.nOrig && idx < ix.nOrig {
			ix.ents[idx].done = true
			ix.ents[idx].dupBase = true
			return true, nil
		}
		return false, corrupt("object %s appears twice in the pack", ix.ents[idx].id)
	}
	ix.ents[idx].done = true
	return false, nil
}

func readOfs(s *stream) (int64, error) {
	c, err := s.ReadByte()
	if err != nil {
		return 0, corruptEOF(err, "an entry header")
	}
	off := int64(c & 0x7f)
	for c&0x80 != 0 {
		if off >= 1<<49 {
			return 0, corrupt("OFS_DELTA offset overflows")
		}
		if c, err = s.ReadByte(); err != nil {
			return 0, corruptEOF(err, "an entry header")
		}
		off = (off+1)<<7 | int64(c&0x7f)
	}
	return off, nil
}

func (ix *indexer) findOffset(off int64) int {
	i := sort.Search(len(ix.ents), func(i int) bool { return ix.ents[i].off >= off })
	if i < len(ix.ents) && ix.ents[i].off == off {
		return i
	}
	return -1
}

// headWriter keeps the first bytes written to it, enough for two size varints.
type headWriter struct {
	b [2 * 6]byte
	n int
}

func (h *headWriter) Write(p []byte) (int, error) {
	h.n += copy(h.b[h.n:], p)
	return len(p), nil
}

// readDeltaHead inflates a delta payload without keeping it, reading only
// its two size varints (a delta result larger than the object limit is
// refused here, before pass two allocates anything). The stream is inflated,
// so it is charged, like any other; so is the announced result, which pass two
// will produce, against the total.
func (ix *indexer) readDeltaHead(zr io.Reader, e *entry) error {
	if err := ix.b.chargeInflated(int64(e.size)); err != nil {
		return err
	}
	var head headWriter
	if err := inflateExact(zr, int(e.size), &head); err != nil {
		return err
	}
	// A malformed header is refused when the delta is applied, which reads it
	// again; here rs is 0 then.
	_, rs, _, _ := deltaHeader(head.b[:head.n])
	if rs > uint64(ix.lim.MaxObjectBytes) {
		return limitErr("delta result of %d bytes, the limit is %d", rs, ix.lim.MaxObjectBytes)
	}
	e.rsize = int32(rs)
	ix.declared += int64(rs)
	if ix.declared > ix.lim.MaxTotalBytes {
		return limitErr("objects total more than %d bytes", ix.lim.MaxTotalBytes)
	}
	return nil
}

// hashEntry computes the id of a whole object and, for commits, trees and
// tags, checks it strictly and collects its links. A blob is streamed.
func (ix *indexer) hashEntry(zr io.Reader, e *entry) error {
	if err := ix.b.chargeInflated(int64(e.size)); err != nil {
		return err
	}
	h := newObjectHash(e.typ, int(e.size))
	if e.typ == Blob {
		if err := inflateExact(zr, int(e.size), h); err != nil {
			return err
		}
	} else {
		if err := ix.growScratch(int(e.size)); err != nil {
			return err
		}
		w := &sliceWriter{b: ix.scratch[:0]}
		if err := inflateExact(zr, int(e.size), io.MultiWriter(h, w)); err != nil {
			return err
		}
		id, err := objectID(h)
		if err != nil {
			return err
		}
		e.id = id
		return ix.check(id, e.typ, w.b)
	}
	id, err := objectID(h)
	if err != nil {
		return err
	}
	e.id = id
	return nil
}

// check parses an object strictly and keeps its links, which are charged as
// they are stored (a parse stops at the first link past MaxLinks or past the
// budget).
func (ix *indexer) check(id ID, t Type, data []byte) error {
	n := len(ix.links)
	s := &linkSink{b: ix.b, links: ix.links, max: ix.lim.MaxLinks, alive: ix.aliveCheck}
	err := parseInto(t, data, s)
	if err != nil {
		ix.links = s.links[:n] // the links of a refused object are dropped
		return err
	}
	for i := n; i < len(s.links); i++ {
		s.links[i].From = id
	}
	ix.links = s.links
	return nil
}

// ---- pass two: deltas ----------------------------------------------------

// reader reads the pack file from off, with one buffer for the whole call.
func (ix *indexer) reader(off int64) *bufio.Reader {
	sr := io.NewSectionReader(ix.f, off, 1<<62)
	if ix.br == nil {
		ix.br = bufio.NewReaderSize(sr, 4096)
	} else {
		ix.br.Reset(sr)
	}
	return ix.br
}

// whole inflates the entry i (a whole object, or the payload of a delta) into
// memory, charging it before it is allocated.
func (ix *indexer) whole(i int32) ([]byte, error) {
	e := &ix.ents[i]
	if err := ix.b.chargeInflated(int64(e.size)); err != nil {
		return nil, err
	}
	if err := ix.b.chargeLive(int64(e.size)); err != nil {
		return nil, err
	}
	zr, err := ix.inflater(ix.reader(e.dataOff))
	if err != nil {
		return nil, err
	}
	w := &sliceWriter{b: make([]byte, 0, e.size)}
	// The deadline is asked every scanSlice bytes of the inflate: one entry may
	// be as large as MaxObjectBytes.
	if err := inflateExact(&aliveReader{r: zr, alive: ix.aliveCheck}, int(e.size), w); err != nil {
		return nil, err
	}
	return w.b, nil
}

// kidIter walks the deltas that depend on one entry: its OFS_DELTA list, then
// the run of ix.refs whose base id is its id.
type kidIter struct {
	ofs    int32 // index+1 of the next OFS_DELTA
	lo, hi int   // the rest of the run in ix.refs
}

func (ix *indexer) kids(i int32) kidIter {
	it := kidIter{ofs: ix.ents[i].firstOfs}
	// Only registered entries (whose id is known) have kids asked for.
	id := &ix.ents[i].id
	it.lo = sort.Search(len(ix.refs), func(j int) bool {
		return bytes.Compare(ix.ents[ix.refs[j]].baseID[:], id[:]) >= 0
	})
	it.hi = it.lo + sort.Search(len(ix.refs)-it.lo, func(j int) bool {
		return bytes.Compare(ix.ents[ix.refs[it.lo+j]].baseID[:], id[:]) > 0
	})
	return it
}

func (ix *indexer) hasNext(it *kidIter) bool { return it.ofs != 0 || it.lo < it.hi }

func (ix *indexer) nextKid(it *kidIter) int32 {
	if it.ofs != 0 {
		k := it.ofs - 1
		it.ofs = ix.ents[k].nextOfs
		return k
	}
	k := ix.refs[it.lo]
	it.lo++
	return k
}

// walk resolves every delta that depends on entry i, whose content is data.
// It owns data: it is released (accounted) before the last child is entered,
// so a chain holds two buffers, not its depth.
//
// It is iterative: one frame per delta level on ix.stack, whose capacity is
// charged to the budget like any table (a recursive walk used about 250 bytes
// of goroutine stack per level, 1 MiB at the default depth of 4095, which
// nothing charged and which grew linearly with MaxDeltaDepth).
func (ix *indexer) walk(i int32, typ Type, data []byte) error {
	var err error
	if ix.stack, err = growTo(ix.b, ix.stack[:0], 1); err != nil {
		return err
	}
	ix.stack = append(ix.stack, frame{it: ix.kids(i), data: data, idx: i})
	for len(ix.stack) > 0 {
		top := len(ix.stack) - 1
		f := &ix.stack[top]
		if !ix.hasNext(&f.it) {
			ix.b.releaseLive(int64(len(f.data)))
			f.data = nil
			ix.stack = ix.stack[:top]
			continue
		}
		k := ix.nextKid(&f.it)
		if err := ix.aliveCheck(); err != nil {
			return err
		}
		if len(ix.stack) > ix.lim.MaxDeltaDepth { // this level is the child's parent: depth+1
			return limitErr("delta chain deeper than %d", ix.lim.MaxDeltaDepth)
		}
		d, err := ix.whole(k) // a delta's payload is inflated like any entry
		if err != nil {
			return err
		}
		rs := int64(ix.ents[k].rsize)
		if err := ix.b.chargeLive(rs); err != nil {
			return err
		}
		if err := ix.b.chargeWork(chDelta, rs); err != nil {
			return err
		}
		res, err := ApplyDelta(f.data, d, int(rs))
		ix.b.releaseLive(int64(len(d)))
		if err != nil {
			if errors.Is(err, ErrCorrupt) {
				if cerr := ix.collisionAt(f.idx, typ, f.data); cerr != nil {
					return cerr
				}
			}
			return err
		}
		if ix.hooks != nil && ix.hooks.delta != nil {
			ix.hooks.delta(len(res))
		}
		e := &ix.ents[k]
		dupOfBase := false
		if ix.visit != nil {
			// Replay over an indexed pack (Result.Walk): ids and types
			// are known and were checked. The copy of an appended base that a
			// delta built again was visited with that base.
			if e.dupBase {
				dupOfBase = true
				if ix.visitDup != nil {
					if err := ix.visitDup(k, typ, res); err != nil {
						return err
					}
				}
			} else if err := ix.visit(e.id, typ, res); err != nil {
				return err
			}
		} else {
			e.typ = typ
			id, herr := hashObjectCD(typ, res)
			if herr != nil {
				return herr
			}
			e.id = id
			skip, err := ix.register(k)
			if err != nil {
				return err
			}
			if !skip {
				if err := ix.check(id, typ, res); err != nil {
					return err
				}
			}
			dupOfBase = skip
		}
		if !ix.hasNext(&f.it) {
			ix.b.releaseLive(int64(len(f.data)))
			f.data = nil
		}
		it := ix.kids(k)
		if dupOfBase {
			// The REF_DELTA kids of this id were resolved from the appended
			// copy; the OFS_DELTA kids of THIS entry were not, and are walked
			// from here (else the verdict depends on the order of the ids).
			it = kidIter{ofs: ix.ents[k].firstOfs}
			if !ix.hasNext(&it) {
				ix.b.releaseLive(int64(len(res)))
				continue
			}
		}
		// The child's frame: its capacity is charged before it is stored.
		if ix.stack, err = growTo(ix.b, ix.stack, len(ix.stack)+1); err != nil {
			return err
		}
		ix.stack = append(ix.stack, frame{it: it, data: res, idx: k})
	}
	return nil
}

// frame is one level of walk: the delta children still to be applied to data.
type frame struct {
	it   kidIter
	data []byte
	idx  int32 // the entry whose content data is
}

// releaseStack gives back what the resolver's stack was charged.
func (ix *indexer) releaseStack() {
	ix.b.releaseLive(int64(cap(ix.stack)) * int64(unsafe.Sizeof(frame{})))
	ix.stack = nil
}

// resolve resolves every delta: those whose base is in the pack first, then
// those whose base is in the store (thin pack), whose bases are appended to
// the pack by finish.
func (ix *indexer) resolve() error {
	defer ix.releaseStack()
	n := int32(len(ix.ents))
	for i := int32(0); i < n; i++ {
		e := &ix.ents[i]
		if e.delta != 0 {
			continue
		}
		if it := ix.kids(i); !ix.hasNext(&it) {
			continue
		}
		data, err := ix.whole(i)
		if err != nil {
			return err
		}
		if err := ix.walk(i, e.typ, data); err != nil {
			return err
		}
	}
	// What is left depends on a base outside the pack, or on a cycle.
	// A base from the store may itself be the base of a delta whose own id
	// is the base of another: each round fetches what is still missing and
	// walks it, until a round fetches nothing. ix.refs is sorted by base id,
	// so the missing bases come out of it in order, once each.
	for {
		progress := false
		for j := 0; j < len(ix.refs); {
			first := &ix.ents[ix.refs[j]]
			id := first.baseID
			end := j
			pending := false
			for end < len(ix.refs) && ix.ents[ix.refs[end]].baseID == id {
				if e := &ix.ents[ix.refs[end]]; !e.done && !e.absent {
					pending = true
				}
				end++
			}
			run := ix.refs[j:end]
			j = end
			if !pending {
				continue
			}
			if err := ix.aliveCheck(); err != nil {
				return err
			}
			if _, ok := ix.ids.get(ix.ents, id); ok {
				continue // an earlier base of this round resolved it
			}
			missing := func() {
				for _, k := range run {
					ix.ents[k].absent = true
				}
			}
			if ix.st == nil {
				missing()
				continue
			}
			typ, data, err := ix.readStore(id)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					missing()
					continue
				}
				return err
			}
			idx, err := ix.appendBase(id, typ, data)
			if err != nil {
				return err
			}
			if err := ix.walk(idx, typ, data); err != nil {
				return err
			}
			progress = true
		}
		if !progress {
			break
		}
	}
	for i := range ix.ents {
		if !ix.ents[i].done {
			return ErrMissingBase
		}
	}
	return nil
}

// ---- thin bases ------------------------------------------------------------

// offsetWriter writes at an increasing offset of the pack file.
type offsetWriter struct {
	f   io.WriterAt
	off int64
	b   *budget // when set, every write is charged to the quarantine first
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	if w.b != nil {
		if err := w.b.chargeDisk(int64(len(p))); err != nil {
			return 0, err
		}
	}
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

// appendBase writes a store object as a whole entry at the end of the pack
// file (after the received trailer, which finish rewrites), and registers it.
// The entry is deflated straight into the file, with its CRC computed on the
// way: only the deflater's own state is held beside the object.
func (ix *indexer) appendBase(id ID, typ Type, data []byte) (int32, error) {
	got, err := hashObjectCD(typ, data)
	if err != nil {
		return 0, err
	}
	if got != id {
		return 0, errors.New("packfile: the store returned an object that does not match its id")
	}
	if ix.appendAt == 0 {
		fi, err := ix.f.Stat()
		if err != nil {
			return 0, err
		}
		ix.appendAt = fi.Size() - sha1.Size
		ix.nOrig = int32(len(ix.ents))
	}
	if ix.ents, err = growTo(ix.b, ix.ents, len(ix.ents)+1); err != nil {
		return 0, err
	}
	// The entry's share of what finish needs is reserved, as for a received one.
	if err := ix.b.chargeLive(perEntryReserve + compressorBytes); err != nil {
		return 0, err
	}
	ix.reserved += perEntryReserve
	defer ix.b.releaseLive(compressorBytes)

	var hdr []byte
	n := uint64(len(data))
	c := byte(typ)<<4 | byte(n&15)
	n >>= 4
	for n > 0 {
		hdr = append(hdr, c|0x80)
		c = byte(n & 0x7f)
		n >>= 7
	}
	hdr = append(hdr, c)
	off := ix.appendAt
	crc := crc32.NewIEEE()
	// The bytes of the base go to the quarantine file and are charged to
	// MaxQuarantineBytes before each write (a 768-byte thin pack wrote 67 MB).
	ow := &offsetWriter{f: ix.f, off: off, b: ix.b}
	bw := bufio.NewWriterSize(io.MultiWriter(ow, crc), 32<<10)
	bw.Write(hdr)
	zw, err := zlib.NewWriterLevel(bw, flate.BestSpeed)
	if err != nil {
		panic(err) // the level is a constant of the package
	}
	// Every failure is the file's, and sticks in bw: one check says it.
	_, werr := zw.Write(data)
	if err := errors.Join(werr, zw.Close(), bw.Flush()); err != nil {
		return 0, err
	}
	ix.appendAt = ow.off
	idx := int32(len(ix.ents))
	ix.ents = append(ix.ents, entry{off: off, id: id, typ: typ, crc: crc.Sum32(),
		dataOff: off + int64(len(hdr)), size: int32(len(data))})
	if _, err := ix.register(idx); err != nil {
		return 0, err
	}
	ix.appended++
	ix.bases = append(ix.bases, id)
	return idx, nil
}
