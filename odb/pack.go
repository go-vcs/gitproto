package odb

import (
	"context"
	"io"
	"io/fs"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// pack is one opened pack/idx pair.
type pack struct {
	name     string
	f        *os.File
	fi       fs.FileInfo // the file f was opened from, to tell that it is still there
	size     int64
	cached   bool         // ReadAt goes through cache (Limits.ReadCache)
	cache    blockCache   // blocks of f, behind ReadAt (blockcache.go)
	seenAt   atomic.Int64 // nanoseconds since packClock when Store.packCurrent last saw the file there; 0 = never
	idx      *idx
	idxBytes int64                    // what the idx holds in memory, counted against MaxIdxTotalBytes
	rev      atomic.Pointer[revIndex] // reverse index, built on first use (rawentry.go)
	revWait  chan struct{}            // under Store.mu: non-nil while a call makes rev, closed when it is done
	revBad   *revRefusal              // why rev was refused; only the call that makes rev touches it

	// refs counts the holders: the store while it lists the pack, and every
	// call that found an object in it (a lease). The file is closed when the
	// last one lets go, so a pack that gc deleted is closed as soon as no call
	// reads it, and never under a reader.
	refs atomic.Int64
}

// acquire takes a reference unless the pack has already been closed.
func (p *pack) acquire() bool {
	for {
		r := p.refs.Load()
		if r <= 0 {
			return false
		}
		if p.refs.CompareAndSwap(r, r+1) {
			return true
		}
	}
}

// unref lets go of a reference and closes the file after the last.
func (p *pack) unref() error {
	if p.refs.Add(-1) == 0 {
		return p.f.Close()
	}
	return nil
}

// lease is the packs one call holds open. A call takes a pack through
// findPacked and releases them all when it returns.
type lease struct {
	held  []*pack
	room  [2]*pack      // the first packs held live here
	fresh time.Duration // how long a look at a pack file is trusted, see WithPackRecheck
	lend  bool          // the caller takes the delta cache's bytes without a copy, see ReadLent
}

func (l *lease) take(p *pack) bool {
	for _, h := range l.held {
		if h == p {
			return true
		}
	}
	if !p.acquire() {
		return false
	}
	if l.held == nil {
		l.held = l.room[:0] // most calls hold one pack: no allocation for it
	}
	l.held = append(l.held, p)
	return true
}

func (l *lease) release() {
	for _, p := range l.held {
		p.unref()
	}
	l.held = nil
}

// end is where the entries stop: the 20-byte checksum follows.
func (p *pack) end() int64 { return p.size - packTrailer }

const (
	kindOfsDelta = 6
	kindRefDelta = 7
	// maxEntryHeader: an 8-byte size varint, then a 10-byte OFS offset or a
	// 20-byte base name.
	maxEntryHeader = 8 + 20
)

// entryHeader is a decoded pack entry header (gitformat-pack, "Pack entry
// header"): the type, the size of the inflated data (for a delta, of the delta
// itself), and, for a delta, where its base is.
type entryHeader struct {
	kind int
	size uint64
	n    int         // header length in bytes
	rel  uint64      // OFS_DELTA: distance back to the base entry
	base packfile.ID // REF_DELTA: the base object
}

// parseEntryHeader decodes the header at the start of b. Types 0 and 5, a size
// that does not fit 64 bits, and an OFS_DELTA offset that overflows are
// refused. (A size of 9 or more varint bytes can still be decoded here; the
// 8-byte room of maxEntryHeader then truncates a REF_DELTA header, which
// readHeader refuses as corrupt, and such a size is above every bound anyway.)
func parseEntryHeader(b []byte) (entryHeader, error) {
	var h entryHeader
	if len(b) == 0 {
		return h, corrupt("pack entry header truncated")
	}
	c := b[0]
	h.kind = int(c>>4) & 7
	h.size = uint64(c & 15)
	shift := uint(4)
	i := 1
	for c&0x80 != 0 {
		if i >= len(b) {
			return h, corrupt("pack entry header truncated")
		}
		c = b[i]
		i++
		part := uint64(c & 0x7f)
		if shift >= 64 || part<<shift>>shift != part {
			return h, limitf("pack entry size does not fit 64 bits")
		}
		h.size |= part << shift
		shift += 7
	}
	switch h.kind {
	case int(packfile.Commit), int(packfile.Tree), int(packfile.Blob), int(packfile.Tag):
	case kindOfsDelta:
		// off = c & 127; while c & 128 { off += 1; c = next; off = off<<7 + c&127 }
		if i >= len(b) {
			return h, corrupt("pack entry header truncated")
		}
		c = b[i]
		i++
		off := uint64(c & 0x7f)
		for c&0x80 != 0 {
			if i >= len(b) {
				return h, corrupt("pack entry header truncated")
			}
			if off >= 1<<56 {
				return h, corrupt("OFS_DELTA offset overflows")
			}
			off++
			c = b[i]
			i++
			off = off<<7 | uint64(c&0x7f)
		}
		h.rel = off
	case kindRefDelta:
		if len(b)-i < 20 {
			return h, corrupt("pack entry header truncated")
		}
		copy(h.base[:], b[i:])
		i += 20
	default:
		return h, corrupt("pack entry has invalid type %d", h.kind)
	}
	h.n = i
	return h, nil
}

// readHeader reads and decodes the entry header at off.
func (p *pack) readHeader(off int64) (entryHeader, error) {
	var buf [maxEntryHeader]byte
	n := int64(len(buf))
	if rest := p.end() - off; rest < n {
		n = rest
	}
	if n <= 0 {
		return entryHeader{}, corrupt("pack %s: entry at %d is outside the pack", p.name, off)
	}
	got, err := p.ReadAt(buf[:n], off)
	if int64(got) < n {
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return entryHeader{}, err
	}
	return parseEntryHeader(buf[:n])
}

// step is one entry on a delta chain.
type step struct {
	p   *pack
	off int64
	h   entryHeader
}

type visitKey struct {
	p   *pack
	off int64
}

// chain is the entries from an object down to its base. The last step is
// packed base when baseLoose is false; otherwise the base is the loose object
// baseID (a REF_DELTA whose base lives outside every pack).
type chain struct {
	steps     []step
	baseLoose bool
	baseID    packfile.ID
}

// walk follows OFS_DELTA and REF_DELTA entries from (p, off) to the base,
// reading headers only. It refuses a chain deeper than MaxDeltaDepth, and a
// base that was already visited (a cycle: possible through REF_DELTA, since an
// OFS_DELTA base is always strictly earlier in the file).
func (s *Store) walk(ctx context.Context, l *lease, p *pack, off int64) (chain, error) {
	c := chain{steps: make([]step, 0, 3)}
	var seen map[visitKey]struct{}
	for {
		if err := ctx.Err(); err != nil {
			return c, err
		}
		if len(c.steps) > s.lim.MaxDeltaDepth {
			return c, limitf("delta chain deeper than %d", s.lim.MaxDeltaDepth)
		}
		k := visitKey{p, off}
		if len(c.steps) >= 16 && seen == nil {
			seen = make(map[visitKey]struct{}, 32)
			for _, st := range c.steps {
				seen[visitKey{st.p, st.off}] = struct{}{}
			}
		}
		if seen != nil {
			if _, dup := seen[k]; dup {
				return c, corrupt("delta chain loops back to %d in pack %s", off, p.name)
			}
			seen[k] = struct{}{}
		} else {
			for _, st := range c.steps {
				if st.p == p && st.off == off {
					return c, corrupt("delta chain loops back to %d in pack %s", off, p.name)
				}
			}
		}
		h, err := p.readHeader(off)
		if err != nil {
			return c, err
		}
		c.steps = append(c.steps, step{p, off, h})
		switch h.kind {
		case kindOfsDelta:
			if h.rel == 0 || h.rel > uint64(off-packHeader) {
				return c, corrupt("OFS_DELTA at %d points %d bytes back, outside the pack", off, h.rel)
			}
			off -= int64(h.rel)
		case kindRefDelta:
			bp, bo, ok := s.findPacked(l, h.base)
			if !ok {
				c.baseLoose, c.baseID = true, h.base
				return c, nil
			}
			p, off = bp, bo
		default:
			return c, nil
		}
	}
}

// inflateAt inflates the zlib data of the entry (declared size want, at most
// bound) and charges the budget.
func (s *Store) inflateAt(ctx context.Context, st step, bound uint64, b *budget) ([]byte, error) {
	if st.h.size > bound {
		return nil, limitf("pack entry at %d declares %d bytes, bound is %d", st.off, st.h.size, bound)
	}
	if err := b.take(st.h.size); err != nil {
		return nil, err
	}
	start := st.off + int64(st.h.n)
	src := io.NewSectionReader(st.p, start, st.p.end()-start)
	in, err := newInflater(ctx, &guard{ctx: ctx, r: src, left: compressedBound(st.h.size)})
	if err != nil {
		return nil, err
	}
	defer in.release()
	return readExact(ctx, in.zr, nil, st.h.size)
}

// readPacked reconstructs the object at (p, off).
func (s *Store) readPacked(ctx context.Context, l *lease, p *pack, off int64, max int, b *budget) (packfile.Type, []byte, error) {
	if s.dcache != nil {
		if t, d, ok := s.dcache.get(p, off); ok {
			if len(d) > max {
				return 0, nil, limitf("object at %d is %d bytes, the limit is %d", off, len(d), max)
			}
			if err := b.takeShared(uint64(len(d))); err != nil {
				return 0, nil, err
			}
			if l.lend {
				return t, d, nil
			}
			return t, append([]byte(nil), d...), nil
		}
	}
	c, err := s.walk(ctx, l, p, off)
	if err != nil {
		return 0, nil, err
	}
	deltas := c.steps
	left := -1 // deltas still to apply once the delta cache has answered
	var t packfile.Type
	var cur []byte
	if c.baseLoose {
		// Charged once the base is there: without it, read starts again.
		t, cur, err = s.readLooseBase(ctx, c.baseID, b)
		if err != nil {
			return 0, nil, err
		}
		if err := b.takeShared(uint64(len(cur))); err != nil {
			return 0, nil, err
		}
		if err := b.takeChain(c); err != nil {
			return 0, nil, err
		}
	} else {
		if len(c.steps) > 1 { // an object stored whole costs no delta work
			if err := b.takeChain(c); err != nil {
				return 0, nil, err
			}
		}
		base := c.steps[len(c.steps)-1]
		deltas = c.steps[:len(c.steps)-1]
		t = packfile.Type(base.h.kind)
		bound := uint64(s.lim.MaxObjectBytes)
		if len(deltas) == 0 && uint64(max) < bound {
			bound = uint64(max)
		}
		cur, left, err = s.baseFromCache(ctx, base, deltas, max, bound, b)
		if err != nil {
			return 0, nil, err
		}
	}
	if left >= 0 {
		deltas = deltas[:left]
	}
	deltaBound := uint64(s.lim.MaxObjectBytes) + uint64(s.lim.MaxObjectBytes)/64 + 32
	for i := len(deltas) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		d, err := s.inflateAt(ctx, deltas[i], deltaBound, b)
		if err != nil {
			return 0, nil, err
		}
		lim := s.lim.MaxObjectBytes
		if i == 0 && max < lim {
			lim = max
		}
		cur, err = packfile.ApplyDelta(cur, d, lim)
		if err != nil {
			return 0, nil, err
		}
		if err := b.takeWork(uint64(len(cur))); err != nil {
			return 0, nil, err
		}
		if err := b.takeShared(uint64(len(cur))); err != nil {
			return 0, nil, err
		}
		if s.dcache != nil && !c.baseLoose {
			s.dcache.put(deltas[i].p, deltas[i].off, t, cur)
			if i == 0 {
				if l.lend {
					return t, cur, nil
				}
				return t, append([]byte(nil), cur...), nil
			}
		}
	}
	return t, cur, nil
}

// baseFromCache returns the content to start applying deltas from, and how many
// of deltas (counted from the object) are still to apply: the nearest cached
// link, else the inflated base (which it then caches).
func (s *Store) baseFromCache(ctx context.Context, base step, deltas []step, max int, bound uint64, b *budget) ([]byte, int, error) {
	if s.dcache != nil {
		// deltas[0] is the object itself, which readPacked asked the cache for.
		for i := 1; i < len(deltas); i++ {
			if _, d, ok := s.dcache.get(deltas[i].p, deltas[i].off); ok {
				return d, i, nil
			}
		}
	}
	cur, err := s.inflateAt(ctx, base, bound, b)
	if err != nil {
		return nil, 0, err
	}
	if s.dcache != nil && len(deltas) > 0 {
		s.dcache.put(base.p, base.off, packfile.Type(base.h.kind), cur)
	}
	return cur, len(deltas), nil
}

// typeOfPacked is the type of the object at (p, off): the type of the base of
// its chain, found from headers alone.
func (s *Store) typeOfPacked(ctx context.Context, l *lease, p *pack, off int64) (packfile.Type, error) {
	c, err := s.walk(ctx, l, p, off)
	if err != nil {
		return 0, err
	}
	if c.baseLoose {
		t, _, ok, err := s.readLoose(ctx, c.baseID, 0, nil, true)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, missingBase(c.baseID)
		}
		return t, nil
	}
	return packfile.Type(c.steps[len(c.steps)-1].h.kind), nil
}

func missingBase(id packfile.ID) error {
	return wrapf(packfile.ErrMissingBase, "delta base %s is in no pack and not loose", id)
}

// readLooseBase reads a REF_DELTA base that is a loose object.
func (s *Store) readLooseBase(ctx context.Context, id packfile.ID, b *budget) (packfile.Type, []byte, error) {
	t, data, ok, err := s.readLoose(ctx, id, s.lim.MaxObjectBytes, b, false)
	if err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, missingBase(id)
	}
	return t, data, nil
}
