package odb

import (
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/go-vcs/gitproto/packfile"
)

// Entry kinds: the type field of a pack entry header (gitformat-pack, "Pack
// entry header"). For a loose object Kind is its object type (1 to 4).
const (
	KindCommit   = int(packfile.Commit)
	KindTree     = int(packfile.Tree)
	KindBlob     = int(packfile.Blob)
	KindTag      = int(packfile.Tag)
	KindOfsDelta = kindOfsDelta
	KindRefDelta = kindRefDelta
)

// ErrNoCRC: the entry is a loose object, which has no stored CRC32.
var ErrNoCRC = errors.New("odb: a loose object has no stored CRC32")

// Entry says where and how one object is stored, so that its stored bytes can
// be copied without inflating them (a pack writer reuses them).
//
// An Entry holds its pack open: the caller must Close it. A pack that gc
// deleted meanwhile stays readable until then.
type Entry struct {
	ID    packfile.ID
	Loose bool
	// Kind: the in-pack entry type (KindCommit ... KindRefDelta), or for a loose
	// object its type.
	Kind int
	// Size is the inflated size of the entry's data: for a delta, the size of
	// the delta payload. For a loose object, the size of the object.
	Size uint64
	// ResultSize is the size of the object itself: Size, except for a delta,
	// where it is the target size read from the delta header.
	ResultSize uint64

	// Pack entries only.
	Pack      string // pack name, "pack-<hex>"
	Offset    int64  // offset of the entry header in the pack
	HeaderLen int    // bytes of the entry header
	// DataLen is the stored (compressed) bytes after the header: the next
	// entry's offset (or the start of the pack checksum) minus Offset and
	// HeaderLen, which is how pack-objects sizes a reused entry.
	DataLen int64
	// BaseOffset is the pack offset of the base of an OFS_DELTA; BaseID is the
	// base object of either kind of delta (for an OFS_DELTA it is found through
	// the reverse index).
	BaseOffset int64
	BaseID     packfile.ID
	// CRC is the CRC32 (IEEE) of the stored entry, header included, as the idx
	// records it. VerifyCRC compares it with the bytes in the pack.
	CRC uint32
	// PackSum is the checksum that ends the pack, so a caller can tell that two
	// entries come from the same pack file.
	PackSum [20]byte

	ref *entryRef // nil for a loose object
}

// entryRef is the one reference an Entry holds on its pack. Copies of the Entry
// share it, so that it is released once whoever closes it.
type entryRef struct{ p atomic.Pointer[pack] }

// held is the pack the entry holds open, nil once closed (or for a loose object).
func (e *Entry) held() *pack {
	if e.ref == nil {
		return nil
	}
	return e.ref.p.Load()
}

// Close lets go of the pack. It is safe to call more than once, from several
// goroutines, and on a copy of the Entry: copies share one reference, and the
// first Close releases it for all of them.
func (e *Entry) Close() error {
	if e.ref == nil {
		return nil
	}
	p := e.ref.p.Swap(nil)
	if p == nil {
		return nil
	}
	return p.unref()
}

// Raw reads the stored bytes after the entry header (DataLen of them): the
// zlib stream of the data. It never reads past the entry. The reader is valid
// until Close; after Close, Raw returns an empty one.
func (e *Entry) Raw() *io.SectionReader {
	p := e.held()
	if p == nil {
		return io.NewSectionReader(eofReaderAt{}, 0, 0)
	}
	return io.NewSectionReader(p, e.Offset+int64(e.HeaderLen), e.DataLen)
}

// RawEntry reads the whole stored entry, header and data: the bytes the CRC32
// covers. The reader is valid until Close, as for Raw.
func (e *Entry) RawEntry() *io.SectionReader {
	p := e.held()
	if p == nil {
		return io.NewSectionReader(eofReaderAt{}, 0, 0)
	}
	return e.section(p)
}

// RawEntryInto is RawEntry into a reader the caller owns, so that a caller
// reading many entries allocates none per entry. *s is overwritten.
func (e *Entry) RawEntryInto(s *io.SectionReader) {
	p := e.held()
	if p == nil {
		*s = *io.NewSectionReader(eofReaderAt{}, 0, 0)
		return
	}
	*s = *io.NewSectionReader(p, e.Offset, int64(e.HeaderLen)+e.DataLen)
}

func (e *Entry) section(p *pack) *io.SectionReader {
	return io.NewSectionReader(p, e.Offset, int64(e.HeaderLen)+e.DataLen)
}

type eofReaderAt struct{}

func (eofReaderAt) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }

var crcBufs = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// VerifyCRC computes the CRC32 of the stored entry and compares it with the
// idx's. A mismatch is packfile.ErrCorrupt. It reads the entry once, 32 KiB at
// a time, and checks ctx between reads. It finds accidental damage, not a
// hostile pack: whoever writes the pack also writes the idx. A Close meanwhile
// does not disturb it.
func (e *Entry) VerifyCRC(ctx context.Context) error {
	if e.Loose {
		return ErrNoCRC
	}
	p := e.held()
	if p == nil || !p.acquire() {
		return ErrClosed
	}
	defer p.unref()
	bp := crcBufs.Get().(*[]byte)
	defer crcBufs.Put(bp)
	r := e.section(p)
	var sum uint32
	var read int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.Read(*bp)
		sum = crc32.Update(sum, crc32.IEEETable, (*bp)[:n])
		read += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if read != int64(e.HeaderLen)+e.DataLen {
		return corrupt("pack %s: entry at %d is shorter than recorded (%d of %d bytes)", e.Pack, e.Offset, read, int64(e.HeaderLen)+e.DataLen)
	}
	if sum != e.CRC {
		return corrupt("pack %s: entry %s at %d has CRC32 %08x, the idx records %08x", e.Pack, e.ID, e.Offset, sum, e.CRC)
	}
	return nil
}

// crc is the stored CRC32 of the i-th object (idx order).
func (x *idx) crc(i int) uint32 {
	return binary.BigEndian.Uint32(x.data[x.names+20*x.n+4*i:])
}

// Locate says how id is stored. A missing object wraps packfile.ErrNotFound; a
// miss rescans objects/pack first, as Read does. The caller closes the Entry.
func (s *Store) Locate(ctx context.Context, id packfile.ID) (*Entry, error) {
	e, err := s.locate(ctx, id)
	return e, s.mapClosed(err)
}

func (s *Store) locate(ctx context.Context, id packfile.ID) (*Entry, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	e, ok, err := s.lookupLocate(ctx, id)
	if ok || !retry(err) {
		return e, err
	}
	if err := s.missRescan(ctx); err != nil {
		return nil, err
	}
	e, ok, err = s.lookupLocate(ctx, id)
	if err != nil || ok {
		return e, err
	}
	return nil, wrapf(packfile.ErrNotFound, "%s", id)
}

func (s *Store) lookupLocate(ctx context.Context, id packfile.ID) (*Entry, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	l := &lease{fresh: packRecheck(ctx)}
	defer l.release()
	if p, off, ok := s.findPacked(l, id); ok {
		e, err := s.packedEntry(ctx, p, off, id)
		return e, err == nil, err
	}
	e, ok, err := s.looseEntry(ctx, id)
	return e, ok && err == nil, err
}

// Base is the entry that Read goes to next when it resolves the delta e, an
// Entry of this store. For an OFS_DELTA that is the copy of BaseID in the same
// pack, which is not always the one Locate(BaseID) gives: several packs may hold
// the object, each stored its own way. For a REF_DELTA it is the one Locate
// gives. It is an error if e is closed (ErrClosed) or is not a delta. The caller
// closes the Entry returned; e stays open.
func (s *Store) Base(ctx context.Context, e *Entry) (*Entry, error) {
	b, err := s.base(ctx, e)
	return b, s.mapClosed(err)
}

func (s *Store) base(ctx context.Context, e *Entry) (*Entry, error) {
	if e.Kind != kindOfsDelta && e.Kind != kindRefDelta {
		return nil, fmt.Errorf("odb: object %s is not stored as a delta", e.ID)
	}
	p := e.held()
	if s.closed.Load() || p == nil || !p.acquire() {
		return nil, ErrClosed
	}
	defer p.unref()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.Kind == kindRefDelta {
		return s.locate(ctx, e.BaseID)
	}
	return s.packedEntry(ctx, p, e.BaseOffset, e.BaseID)
}

// looseEntry reads the header of a loose object.
func (s *Store) looseEntry(ctx context.Context, id packfile.ID) (*Entry, bool, error) {
	f, err := s.openLoose(id)
	if err != nil || f == nil {
		return nil, false, err
	}
	defer f.Close()
	g := &guard{ctx: ctx, r: f, left: 64 << 10}
	in, err := newInflater(ctx, g)
	if err != nil {
		return nil, true, err
	}
	defer in.release()
	var hdr [maxLooseHeader]byte
	n, err := io.ReadFull(in.zr, hdr[:])
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		if p := passErr(ctx, err); p != nil {
			return nil, true, p
		}
		return nil, true, corrupt("loose object %s: %v", id, err)
	}
	t, size, _, err := parseLooseHeader(hdr[:n])
	if err != nil {
		return nil, true, err
	}
	return &Entry{ID: id, Loose: true, Kind: int(t), Size: size, ResultSize: size}, true, nil
}

// packedEntry describes the entry at off in p. It takes its own reference on p.
func (s *Store) packedEntry(ctx context.Context, p *pack, off int64, id packfile.ID) (*Entry, error) {
	i, ok := p.idx.lookup(id)
	if !ok || p.idx.offset(i) != off {
		return nil, corrupt("pack %s: %s is not at offset %d", p.name, id, off)
	}
	h, err := p.readHeader(off)
	if err != nil {
		return nil, err
	}
	r, err := s.revIndex(ctx, p)
	if err != nil {
		return nil, err
	}
	k, ok := r.find(p.idx, off)
	if !ok {
		return nil, corrupt("pack %s: offset %d is not in the reverse index", p.name, off)
	}
	end := p.end()
	if k+1 < len(r.order) {
		end = p.idx.offset(int(r.order[k+1]))
	}
	data := end - off - int64(h.n)
	if data <= 0 {
		return nil, corrupt("pack %s: entry at %d has no room for its data (next entry at %d)", p.name, off, end)
	}
	e := &Entry{
		ID: id, Kind: h.kind, Size: h.size, ResultSize: h.size,
		Pack: p.name, Offset: off, HeaderLen: h.n, DataLen: data,
		CRC: p.idx.crc(i), PackSum: p.idx.packSum,
	}
	switch h.kind {
	case kindOfsDelta:
		e.BaseOffset = off - int64(h.rel) // parseEntryHeader: rel <= off; readHeader's entries start at >= packHeader
		if h.rel == 0 || h.rel > uint64(off-packHeader) {
			return nil, corrupt("OFS_DELTA at %d points %d bytes back, outside the pack", off, h.rel)
		}
		bk, ok := r.find(p.idx, e.BaseOffset)
		if !ok {
			return nil, corrupt("OFS_DELTA at %d: no object starts at its base offset %d", off, e.BaseOffset)
		}
		e.BaseID = p.idx.id(int(r.order[bk]))
	case kindRefDelta:
		e.BaseID = h.base
	}
	if h.kind == kindOfsDelta || h.kind == kindRefDelta {
		rs, err := deltaResultSize(ctx, p, off+int64(h.n), data, h.size)
		if err != nil {
			return nil, err
		}
		e.ResultSize = rs
	}
	if !p.acquire() {
		return nil, ErrClosed
	}
	e.ref = &entryRef{}
	e.ref.p.Store(p)
	return e, nil
}

// deltaResultSize reads the two sizes that start a delta payload (gitformat-pack,
// "Deltified representation") and returns the second, the size of the result.
// It asks for at most 20 inflated bytes, and the compressed input it may read is
// bounded by what 20 bytes can need (compressedBound), never by the size the
// entry declares: a stream of empty blocks yields nothing however long it is.
// The decoder hands over what it has decoded when that bound cuts a longer
// stream, so a large valid delta is read all the same.
func deltaResultSize(ctx context.Context, p *pack, start, dataLen int64, size uint64) (uint64, error) {
	if size < 2 {
		return 0, corrupt("delta payload of %d bytes", size)
	}
	var b [20]byte
	want := min(size, uint64(len(b)))
	src := io.NewSectionReader(p, start, dataLen)
	in, err := newInflater(ctx, &guard{ctx: ctx, r: src, left: compressedBound(want)})
	if err != nil {
		return 0, err
	}
	defer in.release()
	if _, err := io.ReadFull(in.zr, b[:want]); err != nil {
		return 0, inflateErr(ctx, err)
	}
	pos := 0
	var v [2]uint64
	for k := range v {
		var shift uint
		for {
			if pos >= int(want) {
				return 0, corrupt("delta header truncated")
			}
			c := b[pos]
			pos++
			if shift > 56 {
				return 0, limitf("delta size does not fit 63 bits")
			}
			v[k] |= uint64(c&0x7f) << shift
			shift += 7
			if c&0x80 == 0 {
				break
			}
		}
		// shift <= 56 above admits at most 9 bytes, so v[k] < 1<<63 here.
	}
	return v[1], nil
}

// ObjectAt is the reverse index: the object whose entry starts at offset in the
// named pack ("pack-<hex>", as Entry.Pack). It is the object a pack writer
// finds behind an OFS_DELTA offset. A pack that is not held, or an offset where
// no entry starts, is an error (the latter packfile.ErrNotFound).
func (s *Store) ObjectAt(ctx context.Context, packName string, offset int64) (packfile.ID, error) {
	var zero packfile.ID
	if s.closed.Load() {
		return zero, ErrClosed
	}
	var p *pack
	for _, c := range *s.packs.Load() {
		if c.name == packName && c.acquire() {
			p = c
			break
		}
	}
	if p == nil {
		return zero, wrapf(packfile.ErrNotFound, "pack %s", packName)
	}
	defer p.unref()
	r, err := s.revIndex(ctx, p)
	if err != nil {
		return zero, s.mapClosed(err)
	}
	k, ok := r.find(p.idx, offset)
	if !ok {
		return zero, wrapf(packfile.ErrNotFound, "no entry at offset %d of pack %s", offset, packName)
	}
	return p.idx.id(int(r.order[k])), nil
}

// revIndex is a pack's reverse index (gitformat-pack, "pack-*.rev"): order[k]
// is the idx position of the object at the k-th entry of the pack, so
// idx.offset(order[k]) strictly increases with k.
type revIndex struct{ order []uint32 }

// find is the position of the entry that starts at off.
func (r *revIndex) find(x *idx, off int64) (int, bool) {
	k := sort.Search(len(r.order), func(i int) bool { return x.offset(int(r.order[i])) >= off })
	if k < len(r.order) && x.offset(int(r.order[k])) == off {
		return k, true
	}
	return 0, false
}

// revBytes is what the reverse index of a pack of n objects holds in memory.
func revBytes(n int) int64 { return 4 * int64(n) }

// revIndex returns the pack's reverse index, building it on first use: from
// pack-*.rev when that file exists (refused if it is not a faithful reverse
// index of this idx), else by sorting the idx offsets. Its memory is counted
// against MaxIdxTotalBytes together with the idx's, from before it is allocated.
//
// One call per pack does the work; the others wait for it, each until its own
// ctx ends, and one of them takes over if it fails.
func (s *Store) revIndex(ctx context.Context, p *pack) (*revIndex, error) {
	for {
		if r := p.rev.Load(); r != nil {
			return r, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		turn, err := s.takeRevTurn(p)
		if err != nil {
			return nil, err
		}
		if turn.wait == nil {
			return s.makeRev(ctx, p, turn)
		}
		select {
		case <-turn.wait:
		case <-ctx.Done(): // refused at the top of the loop
		}
	}
}

// revTurn is the answer to a call that needs a pack's reverse index: wait for
// the call that is making it (wait is closed when that one is done), or, with a
// nil wait, make it. charged is what was counted against the budget for it.
type revTurn struct {
	wait    <-chan struct{}
	charged int64
}

var revReady = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// takeRevTurn charges the reverse index of p against MaxIdxTotalBytes and gives
// the caller the turn to make it, unless another call has it. A pack the store
// has dropped is not charged: its memory goes with the calls that still read it.
func (s *Store) takeRevTurn(p *pack) (revTurn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.rev.Load() != nil {
		return revTurn{wait: revReady}, nil // made since the caller looked
	}
	if p.revWait != nil {
		return revTurn{wait: p.revWait}, nil
	}
	cost := revBytes(p.idx.n)
	if cost > s.lim.MaxIdxTotalBytes-s.idxTotal {
		return revTurn{}, limitf("reverse index of pack %s (%d bytes) would push the indexes past %d bytes", p.name, cost, s.lim.MaxIdxTotalBytes)
	}
	p.revWait = make(chan struct{})
	if s.known[p.name] != p {
		return revTurn{}, nil
	}
	s.idxTotal += cost
	p.idxBytes += cost // released with the idx when the pack is dropped
	return revTurn{charged: cost}, nil
}

// endRevTurn publishes r, or gives back what was charged when r is nil, and
// wakes the calls that wait.
func (s *Store) endRevTurn(p *pack, t revTurn, r *revIndex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r != nil {
		p.rev.Store(r)
	} else if s.known[p.name] == p { // else the drop has released p.idxBytes already
		s.idxTotal -= t.charged
		p.idxBytes -= t.charged
	}
	close(p.revWait)
	p.revWait = nil
}

// revRefusal is a verdict on the reverse index of a pack, and the .rev file it
// was given on (nil when there was none).
type revRefusal struct {
	err error
	fi  fs.FileInfo
}

// makeRev loads or builds the reverse index of p, for the call that has the
// turn. A refusal of the files themselves is remembered until the .rev file
// changes, so that a bad one is not read and hashed at every call; an error that
// says nothing about them (a context, a limit, a failed read) is not.
func (s *Store) makeRev(ctx context.Context, p *pack, t revTurn) (r *revIndex, err error) {
	defer func() { s.endRevTurn(p, t, r) }()
	// Read before the file is: one replaced in between is read again next time.
	fi, err := s.root.Lstat("pack/" + p.name + ".rev")
	if errors.Is(err, fs.ErrNotExist) {
		fi = nil
	} else if err != nil {
		return nil, err
	}
	if b := p.revBad; b != nil && (b.fi == nil && fi == nil || sameStat(b.fi, fi)) {
		return nil, b.err
	}
	order, err := s.loadRev(ctx, p)
	if err == nil && order == nil {
		if order, err = buildRev(p.idx); err != nil {
			err = wrapf(err, "pack %s", p.name)
		}
	}
	if err != nil {
		if errors.Is(err, packfile.ErrCorrupt) || errors.Is(err, ErrUnsupported) {
			p.revBad = &revRefusal{err: err, fi: fi}
		}
		return nil, err
	}
	return &revIndex{order: order}, nil
}

// buildRev sorts the idx positions by pack offset. Two objects at one offset
// are refused. It is not interruptible by a context: it costs O(n log n) over
// at most MaxIdxBytes/28 objects.
func buildRev(x *idx) ([]uint32, error) {
	order := make([]uint32, x.n)
	for i := range order {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(a, b uint32) int { return cmp.Compare(x.offset(int(a)), x.offset(int(b))) })
	for k := 1; k < len(order); k++ {
		if x.offset(int(order[k-1])) == x.offset(int(order[k])) {
			return nil, corrupt("idx lists two objects at offset %d", x.offset(int(order[k])))
		}
	}
	return order, nil
}

const (
	ridxHeader = 12
	ridxMagic  = 0x52494458
)

// loadRev reads pack-<name>.rev. It returns (nil, nil) when there is none. A
// file that is not exactly the reverse index of this pack (size, signature,
// version, hash id, pack checksum, its own SHA-1, a position out of range, an
// offset order that does not strictly increase) is refused as corrupt: git
// itself trusts such a file after the size and header checks only.
func (s *Store) loadRev(ctx context.Context, p *pack) ([]uint32, error) {
	f, fi, err := openRegular(s.root, "pack/"+p.name+".rev", "reverse index of pack "+p.name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	return parseRev(ctx, f, fi.Size(), p)
}

// parseRev reads the reverse index of p from r, a file of size bytes. A read
// error is returned wrapped, so the caller can tell it from a bad file.
func parseRev(ctx context.Context, f io.Reader, size int64, p *pack) ([]uint32, error) {
	n := p.idx.n
	want := int64(ridxHeader) + revBytes(n) + 2*20
	if size != want {
		return nil, corrupt("reverse index of pack %s is %d bytes, %d objects need %d", p.name, size, n, want)
	}
	h := sha1.New()
	var hdr [ridxHeader]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, fmt.Errorf("reverse index of pack %s: %w", p.name, err)
	}
	h.Write(hdr[:])
	if binary.BigEndian.Uint32(hdr[0:]) != ridxMagic {
		return nil, corrupt("reverse index of pack %s has an unknown signature", p.name)
	}
	if v := binary.BigEndian.Uint32(hdr[4:]); v != 1 {
		return nil, fmt.Errorf("%w: reverse index version %d", ErrUnsupported, v)
	}
	if v := binary.BigEndian.Uint32(hdr[8:]); v != 1 {
		return nil, fmt.Errorf("%w: reverse index hash id %d (only SHA-1)", ErrUnsupported, v)
	}
	order := make([]uint32, n)
	buf := make([]byte, 16<<10)
	for done := 0; done < n; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := min(n-done, len(buf)/4)
		if _, err := io.ReadFull(f, buf[:4*c]); err != nil {
			return nil, fmt.Errorf("reverse index of pack %s: %w", p.name, err)
		}
		h.Write(buf[:4*c])
		for j := 0; j < c; j++ {
			order[done+j] = binary.BigEndian.Uint32(buf[4*j:])
		}
		done += c
	}
	var tr [40]byte
	if _, err := io.ReadFull(f, tr[:]); err != nil {
		return nil, fmt.Errorf("reverse index of pack %s: %w", p.name, err)
	}
	if [20]byte(tr[:20]) != p.idx.packSum {
		return nil, corrupt("reverse index of pack %s carries another pack's checksum", p.name)
	}
	// the file's own checksum covers everything before it, pack checksum included
	h.Write(tr[:20])
	if [20]byte(h.Sum(nil)) != [20]byte(tr[20:]) {
		return nil, corrupt("reverse index of pack %s fails its checksum", p.name)
	}
	prev := int64(-1)
	for k, v := range order {
		if int64(v) >= int64(n) {
			return nil, corrupt("reverse index of pack %s: position %d at %d is out of range", p.name, v, k)
		}
		o := p.idx.offset(int(v))
		if o <= prev {
			return nil, corrupt("reverse index of pack %s is not in offset order at %d", p.name, k)
		}
		prev = o
	}
	return order, nil
}
