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
	"io"
	"os"
	"sort"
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
	// Links are the references of the pack's objects, for CheckConnectivity.
	Links []Link
	// Bytes is the size of the pack stream that was read.
	Bytes int64

	ix *indexer // the entry table, for Objects
}

// Has reports whether id is an object of the pack.
func (r *Result) Has(id ID) bool { _, ok := r.Types[id]; return ok }

type entry struct {
	off     int64 // offset of the entry header in the pack
	dataOff int64 // offset of the compressed data
	crc     uint32
	size    int32 // inflated size (the delta payload's, for a delta)
	rsize   int32 // delta result size
	typ     Type  // the object type; for a delta, set when resolved
	delta   uint8 // 0, typeOfsDelta or typeRefDelta
	done    bool  // id known
	baseIdx int32 // OFS_DELTA: index of the base entry
	baseID  ID    // REF_DELTA: the base
	id      ID
}

type indexer struct {
	ctx  context.Context
	lim  Limits
	st   Store
	f    packFile
	ents []entry
	ids  map[ID]int32

	ofsKids map[int32][]int32
	refKids map[ID][]int32

	total int64 // bytes of every object, deltas' results included
	live  int64
	links []Link
	// scratchLive is what the scratch buffer's capacity added to live.
	scratchLive int64

	visit func(id ID, t Type, data []byte) error // Result.Objects replay only

	zr       io.ReadCloser
	scratch  []byte
	trailer  []byte
	appendAt int64 // where thin bases are appended: the end of the received entries
	appended int
	bases    []ID
}

// Index reads a pack from src, verifies it, resolves its deltas (completing a
// thin pack from st, which may be nil when no thin pack is expected) and
// writes pack-<checksum>.pack and .idx into dir, which must exist and should
// be the caller's quarantine: nothing is written elsewhere. On error nothing
// is left in dir. src is read up to and including the pack trailer and no
// further, but it is read in buffered chunks: the pack must be the last thing
// in the stream.
//
// The announced object count, every size, the chain depth, the live memory,
// the stream length and the elapsed time are bounded by lim; a pack that
// exceeds one is refused with an error wrapping ErrLimit. A pack that is not
// a valid, complete pack is refused with ErrCorrupt or ErrMissingBase.
//
// The timeout and the context interrupt a read of src that blocks: Index
// returns as soon as ctx ends, with ErrLimit ("timeout") or ctx's error. The
// blocked Read of an io.Reader cannot be cancelled and is abandoned: src must
// not be used after Index returned an error from the context (a src with a
// SetReadDeadline, as a net.Conn, is given the deadline too and its read
// returns). The memory held is MaxLiveBytes, which also counts the scratch
// buffer and the collected links; the per-object tables are bounded by
// MaxObjects.
func Index(ctx context.Context, src io.Reader, dir string, st Store, lim Limits) (res *Result, err error) {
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
	ix := &indexer{ctx: ctx, lim: lim, st: st, f: f, ids: map[ID]int32{},
		ofsKids: map[int32][]int32{}, refKids: map[ID][]int32{}}
	sum := sha1.New()
	csrc, undo := withContext(ctx, src)
	defer undo()
	s := newStream(csrc, f, sum, lim.MaxPackBytes)
	if err := ix.readPack(s, sum); err != nil {
		return nil, err
	}
	// Pass one is over: its scratch buffer is released.
	ix.scratch = nil
	ix.live -= ix.scratchLive
	ix.scratchLive = 0
	want := ID{}
	copy(want[:], ix.trailer)
	if err := ix.resolve(); err != nil {
		return nil, err
	}
	if err := ix.compareWithStore(); err != nil {
		return nil, err
	}
	return ix.finish(dir, s.read, want)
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
	present := map[ID]Type{}
	for i := 0; i < n; i++ {
		if err := ix.aliveCheck(); err != nil {
			return err
		}
		id := ix.ents[i].id
		t, ok, err := ix.st.Type(ix.ctx, id)
		if err != nil {
			if cerr := ctxError(ix.ctx); cerr != nil {
				return cerr
			}
			return err
		}
		if ok {
			present[id] = t
		}
	}
	if len(present) == 0 {
		return nil
	}
	v := *ix
	v.live, v.zr = 0, nil
	same := func(id ID, t Type, data []byte) error {
		pt, ok := present[id]
		if !ok {
			return nil
		}
		st, sd, err := ix.st.Read(ix.ctx, id, ix.lim.MaxObjectBytes)
		if err != nil {
			if cerr := ctxError(ix.ctx); cerr != nil {
				return cerr
			}
			return err
		}
		if pt != t || st != t || !bytes.Equal(sd, data) {
			return fmt.Errorf("%w: object %s differs from the one in the store", ErrCollision, id)
		}
		return nil
	}
	v.visit = same
	return v.replay(same)
}

// aliveCheck is called between objects.
func (ix *indexer) aliveCheck() error {
	return ctxError(ix.ctx)
}

func (ix *indexer) addTotal(n int64) error {
	ix.total += n
	if ix.total > ix.lim.MaxTotalBytes {
		return limitErr("objects total more than %d bytes", ix.lim.MaxTotalBytes)
	}
	return nil
}

func (ix *indexer) addLive(n int64) error {
	ix.live += n
	if ix.live > ix.lim.MaxLiveBytes {
		return limitErr("more than %d bytes held while resolving deltas", ix.lim.MaxLiveBytes)
	}
	return nil
}

func (ix *indexer) inflater(r io.Reader) (io.Reader, error) {
	if ix.zr == nil {
		zr, err := zlib.NewReader(r)
		if err != nil {
			return nil, zlibHeaderErr(err)
		}
		ix.zr = zr
		return zr, nil
	}
	// A failed Reset leaves its error in the reader, and the first read
	// returns it, to be classified like any other inflate failure.
	_ = ix.zr.(zlib.Resetter).Reset(r, nil)
	return ix.zr, nil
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
// most the announced, already bounded, size.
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
	ix.ents = make([]entry, 0, min(int(count), 1<<16))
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
	ix.ents = append(ix.ents, e)
	if e.delta == typeOfsDelta {
		ix.ofsKids[e.baseIdx] = append(ix.ofsKids[e.baseIdx], idx)
	} else if e.delta == typeRefDelta {
		ix.refKids[e.baseID] = append(ix.refKids[e.baseID], idx)
	} else if err := ix.register(idx); err != nil {
		return err
	}
	return nil
}

// register records the id of resolved entry idx; a duplicate is refused.
func (ix *indexer) register(idx int32) error {
	e := &ix.ents[idx]
	if _, dup := ix.ids[e.id]; dup {
		return corrupt("object %s appears twice in the pack", e.id)
	}
	ix.ids[e.id] = idx
	e.done = true
	return nil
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

// readDeltaHead inflates a delta payload without keeping it, reading only
// its two size varints (a delta result larger than the object limit is
// refused here, before pass two allocates anything).
// headWriter keeps the first bytes written to it, enough for two size varints.
type headWriter struct {
	b [2 * 6]byte
	n int
}

func (h *headWriter) Write(p []byte) (int, error) {
	h.n += copy(h.b[h.n:], p)
	return len(p), nil
}

func (ix *indexer) readDeltaHead(zr io.Reader, e *entry) error {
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
	return ix.addTotal(int64(rs))
}

// hashEntry computes the id of a whole object and, for commits, trees and
// tags, checks it strictly and collects its links. A blob is streamed.
func (ix *indexer) hashEntry(zr io.Reader, e *entry) error {
	if err := ix.addTotal(int64(e.size)); err != nil {
		return err
	}
	h := newObjectHash(e.typ, int(e.size))
	if e.typ == Blob {
		if err := inflateExact(zr, int(e.size), h); err != nil {
			return err
		}
	} else {
		// The object is held in scratch, which counts against MaxLiveBytes
		// (the whole of its capacity, until pass one ends).
		if need := int64(e.size) - int64(cap(ix.scratch)); need > 0 {
			if err := ix.addLive(need); err != nil {
				return err
			}
			ix.scratchLive += need
			ix.scratch = make([]byte, 0, e.size) // exact: no append doubling
		}
		w := &sliceWriter{b: ix.scratch[:0]}
		if err := inflateExact(zr, int(e.size), io.MultiWriter(h, w)); err != nil {
			return err
		}
		ix.scratch = w.b[:0]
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

const linkBytes = int64(unsafe.Sizeof(Link{}))

func (ix *indexer) check(id ID, t Type, data []byte) error {
	// The parse is bounded: it stops at the first link past MaxLinks, before
	// the slice of an object that is mostly links is built.
	links, err := parseObject(t, data, ix.lim.MaxLinks-len(ix.links))
	if err != nil {
		return err
	}
	for i := range links {
		links[i].From = id
	}
	// The collected links stay until the end: count their capacity, and the
	// transient slice just built, against MaxLiveBytes.
	grow := int64(cap(ix.links)) * linkBytes
	ix.links = append(ix.links, links...)
	grow = int64(cap(ix.links))*linkBytes - grow
	if err := ix.addLive(grow + int64(cap(links))*linkBytes); err != nil {
		return err
	}
	ix.live -= int64(cap(links)) * linkBytes
	return nil
}

// ---- pass two: deltas ----------------------------------------------------

// payload inflates the delta payload of entry i (a delta) from the pack file.
func (ix *indexer) payload(i int32) ([]byte, error) {
	e := &ix.ents[i]
	if err := ix.addLive(int64(e.size)); err != nil {
		return nil, err
	}
	// The reader exists: the base of this delta was inflated before it, or
	// pass one inflated the delta itself. A failed Reset is the first read's.
	ix.zr.(zlib.Resetter).Reset(bufio.NewReaderSize(io.NewSectionReader(ix.f, e.dataOff, 1<<62), 4096), nil)
	w := &sliceWriter{b: make([]byte, 0, e.size)}
	if err := inflateExact(ix.zr, int(e.size), w); err != nil {
		return nil, err
	}
	return w.b, nil
}

// whole inflates the non-delta entry i into memory.
func (ix *indexer) whole(i int32) ([]byte, error) {
	e := &ix.ents[i]
	if err := ix.addLive(int64(e.size)); err != nil {
		return nil, err
	}
	zr, err := ix.inflater(bufio.NewReaderSize(io.NewSectionReader(ix.f, e.dataOff, 1<<62), 4096))
	if err != nil {
		return nil, err
	}
	w := &sliceWriter{b: make([]byte, 0, e.size)}
	if err := inflateExact(zr, int(e.size), w); err != nil {
		return nil, err
	}
	return w.b, nil
}

func (ix *indexer) kids(i int32) []int32 {
	k := ix.ofsKids[i]
	if r := ix.refKids[ix.ents[i].id]; len(r) > 0 {
		k = append(append([]int32(nil), k...), r...)
	}
	return k
}

// walk resolves every delta that depends on entry i, whose content is data.
// It owns data: it is released (accounted) before the last child is entered,
// so a chain holds two buffers, not its depth.
func (ix *indexer) walk(i int32, typ Type, data []byte, depth int) error {
	kids := ix.kids(i)
	for n, k := range kids {
		if err := ix.aliveCheck(); err != nil {
			return err
		}
		if depth+1 > ix.lim.MaxDeltaDepth {
			return limitErr("delta chain deeper than %d", ix.lim.MaxDeltaDepth)
		}
		d, err := ix.payload(k)
		if err != nil {
			return err
		}
		if err := ix.addLive(int64(ix.ents[k].rsize)); err != nil {
			return err
		}
		res, err := ApplyDelta(data, d, ix.lim.MaxObjectBytes)
		ix.live -= int64(len(d))
		if err != nil {
			return err
		}
		e := &ix.ents[k]
		if ix.visit != nil {
			// Replay over an indexed pack (Result.Objects): ids and types
			// are known and were checked.
			if err := ix.visit(e.id, typ, res); err != nil {
				return err
			}
		} else {
			e.typ = typ
			id, herr := hashObjectCD(typ, res)
			if herr != nil {
				return herr
			}
			e.id = id
			if err := ix.register(k); err != nil {
				return err
			}
			if err := ix.check(e.id, typ, res); err != nil {
				return err
			}
		}
		if n == len(kids)-1 {
			ix.live -= int64(len(data))
			data = nil
		}
		if err := ix.walk(k, typ, res, depth+1); err != nil {
			return err
		}
	}
	ix.live -= int64(len(data))
	return nil
}

// resolve resolves every delta: those whose base is in the pack first, then
// those whose base is in the store (thin pack), whose bases are appended to
// the pack by finish.
func (ix *indexer) resolve() error {
	n := int32(len(ix.ents))
	for i := int32(0); i < n; i++ {
		e := &ix.ents[i]
		if e.delta != 0 || !(len(ix.ofsKids[i]) > 0 || len(ix.refKids[e.id]) > 0) {
			continue
		}
		data, err := ix.whole(i)
		if err != nil {
			return err
		}
		if err := ix.walk(i, e.typ, data, 0); err != nil {
			return err
		}
	}
	// What is left depends on a base outside the pack, or on a cycle.
	// A base from the store may itself be the base of a delta whose own id
	// is the base of another: each round fetches what is still missing and
	// walks it, until a round fetches nothing.
	absent := map[ID]bool{}
	for {
		var missing []ID
		seen := map[ID]bool{}
		for i := range ix.ents {
			e := &ix.ents[i]
			if e.done || e.delta != typeRefDelta || seen[e.baseID] || absent[e.baseID] {
				continue
			}
			if _, ok := ix.ids[e.baseID]; !ok {
				seen[e.baseID] = true
				missing = append(missing, e.baseID)
			}
		}
		sort.Slice(missing, func(a, b int) bool { return bytes.Compare(missing[a][:], missing[b][:]) < 0 })
		progress := false
		for _, id := range missing {
			if err := ix.aliveCheck(); err != nil {
				return err
			}
			if _, ok := ix.ids[id]; ok {
				continue // an earlier base of this round resolved it
			}
			if ix.st == nil {
				absent[id] = true
				continue
			}
			typ, data, err := ix.st.Read(ix.ctx, id, ix.lim.MaxObjectBytes)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					absent[id] = true
					continue
				}
				if cerr := ctxError(ix.ctx); cerr != nil {
					return cerr
				}
				return err
			}
			if err := ix.addTotal(int64(len(data))); err != nil {
				return err
			}
			if err := ix.addLive(int64(len(data))); err != nil {
				return err
			}
			idx, err := ix.appendBase(id, typ, data)
			if err != nil {
				return err
			}
			if err := ix.walk(idx, typ, data, 0); err != nil {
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

// appendBase writes a store object as a whole entry at the end of the pack
// file (after the received trailer, which finish rewrites), and registers it.
func (ix *indexer) appendBase(id ID, typ Type, data []byte) (int32, error) {
	if got, err := hashObjectCD(typ, data); err != nil || got != id {
		if err != nil {
			return 0, err
		}
		return 0, errors.New("packfile: the store returned an object that does not match its id")
	}
	if ix.appendAt == 0 {
		fi, err := ix.f.Stat()
		if err != nil {
			return 0, err
		}
		ix.appendAt = fi.Size() - sha1.Size
	}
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
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(data)
	zw.Close()
	entry := append(hdr, z.Bytes()...)
	off := ix.appendAt
	if _, err := ix.f.WriteAt(entry, off); err != nil {
		return 0, err
	}
	ix.appendAt += int64(len(entry))
	idx := int32(len(ix.ents))
	be := entry0(off, id, typ, entry)
	be.dataOff, be.size = off+int64(len(hdr)), int32(len(data))
	ix.ents = append(ix.ents, be)
	if err := ix.register(idx); err != nil {
		return 0, err
	}
	ix.appended++
	ix.bases = append(ix.bases, id)
	return idx, nil
}
