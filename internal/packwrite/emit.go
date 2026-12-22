package packwrite

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"sync"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// The zlib writers and readers are pooled: their state is large (hundreds of
// KiB for a writer), and a pool has no "not made yet" branch to get wrong. A
// stream goes back to its pool reset onto a dummy, so an idle one holds no
// caller's writer, pack or buffer.
var (
	deflaters = sync.Pool{New: func() any { return zlib.NewWriter(io.Discard) }}
	inflaters = sync.Pool{New: func() any {
		// NewReader reads a header, and the empty stream has a valid one
		zr, _ := zlib.NewReader(bytes.NewReader(emptyZlib))
		return zr
	}}
	emptyZlib = []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01}
)

func putDeflater(zw *zlib.Writer) { deflaters.Put(idleDeflater(zw)) }

func putInflater(zr io.ReadCloser) { inflaters.Put(idleInflater(zr)) }

func idleDeflater(zw *zlib.Writer) *zlib.Writer {
	zw.Reset(io.Discard)
	return zw
}

func idleInflater(zr io.ReadCloser) io.ReadCloser {
	zr.(zlib.Resetter).Reset(bytes.NewReader(emptyZlib), nil)
	return zr
}

// appendHeader appends a pack entry header: the type and the size.
func appendHeader(dst []byte, kind int, size uint64) []byte {
	c := byte(kind<<4) | byte(size&15)
	size >>= 4
	for size != 0 {
		dst = append(dst, c|0x80)
		c = byte(size & 0x7f)
		size >>= 7
	}
	return append(dst, c)
}

// appendOfs appends the offset of an OFS_DELTA's base, as the distance back from
// the delta (gitformat-pack: big-endian base-128 with the +1 on each
// continuation). rel is at least 1.
func appendOfs(dst []byte, rel uint64) []byte {
	var b [10]byte
	i := len(b) - 1
	b[i] = byte(rel & 127)
	for rel >>= 7; rel != 0; rel >>= 7 {
		rel--
		i--
		b[i] = 0x80 | byte(rel&127)
	}
	return append(dst, b[i:]...)
}

// counter is where the pack is written: it counts and hashes what goes through.
type counter struct {
	bw *bufio.Writer
	h  hash.Hash
	n  int64
}

func (c *counter) Write(p []byte) (int, error) {
	c.h.Write(p)
	c.n += int64(len(p))
	return c.bw.Write(p)
}

// vreader feeds a stored zlib stream to the inflater a buffer at a time, adding
// every byte it reads to a CRC32, and writes to out what the inflater consumed
// (so bytes after the end of the stream are checked but not copied).
type vreader struct {
	ctx      context.Context
	src      io.Reader
	out      io.Writer
	buf      []byte
	pos, end int
	flushed  int
	crc      uint32
	n        int64
	srcErr   error
	outErr   error
}

func (v *vreader) flush(upto int) {
	if upto > v.flushed && v.outErr == nil {
		_, v.outErr = v.out.Write(v.buf[v.flushed:upto])
	}
	v.flushed = upto
}

func (v *vreader) fill() error {
	v.flush(v.pos)
	if v.outErr != nil {
		return v.outErr
	}
	if v.srcErr != nil {
		return v.srcErr
	}
	if err := v.ctx.Err(); err != nil {
		v.srcErr = err
		return err
	}
	n, err := v.src.Read(v.buf)
	v.crc = crc32.Update(v.crc, crc32.IEEETable, v.buf[:n])
	v.n += int64(n)
	v.pos, v.end, v.flushed = 0, n, 0
	if err != nil {
		v.srcErr = err
		if n > 0 {
			return nil
		}
		return err
	}
	if n == 0 {
		return io.ErrNoProgress
	}
	return nil
}

func (v *vreader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for v.pos == v.end {
		if err := v.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, v.buf[v.pos:v.end])
	v.pos += n
	return n, nil
}

func (v *vreader) ReadByte() (byte, error) {
	for v.pos == v.end {
		if err := v.fill(); err != nil {
			return 0, err
		}
	}
	c := v.buf[v.pos]
	v.pos++
	return c, nil
}

// rest reads the rest of the entry, of dataLen stored bytes, into the CRC. It
// copies it to out when keep is set, and writes nothing more otherwise.
//
// The loop is bounded: each fill that succeeds reads a byte at least, and the
// source is a section of dataLen bytes, so dataLen-n+1 fills reach its end. A
// source still giving bytes after that is not the entry.
func (v *vreader) rest(dataLen int64, keep bool) error {
	if !keep {
		v.flush(v.pos)
		v.pos, v.flushed = v.end, v.end
	} else {
		v.pos = v.end // nothing was inflated: what the first read buffered is copied too
	}
	for left := dataLen - v.n + 1; left > 0; left-- {
		// fill reports an output error itself.
		if err := v.fill(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		v.pos = v.end // the next fill writes it, and reports a write error
		if !keep {
			v.flushed = v.end
		}
	}
	return fmt.Errorf("the source gives more than %d stored bytes", dataLen)
}

type emitter struct {
	ctx context.Context
	p   *Plan
	cw  *counter
	buf []byte
	hdr []byte
	sec io.SectionReader // the entry being copied, reused by reuse
	v   vreader          // its verifier, reused by reuse
	zw  *zlib.Writer     // taken from deflaters at the first object deflated again
	// work is what is left of MaxDeltaWork. The plan counted the chains as they
	// were; the source charges the ones it goes through.
	work int64
}

// Write writes the pack to w. It can be called once: it releases the packs the
// plan holds. An error after the first byte leaves a pack without its trailer.
func (p *Plan) Write(ctx context.Context, w io.Writer) (n int64, err error) {
	if p.used || p.closed {
		return 0, fmt.Errorf("packwrite: the plan was already written or closed")
	}
	p.used = true
	defer p.Close()
	cw := &counter{bw: bufio.NewWriterSize(w, 64<<10), h: sha1.New()}
	em := &emitter{ctx: ctx, p: p, cw: cw, buf: make([]byte, 32<<10), work: p.lim.MaxDeltaWork}
	var head [12]byte
	copy(head[:], "PACK")
	binary.BigEndian.PutUint32(head[4:], 2)
	binary.BigEndian.PutUint32(head[8:], uint32(len(p.recs)))
	defer func() {
		if em.zw != nil {
			putDeflater(em.zw)
		}
	}()
	cw.Write(head[:])
	written := 0
	var chain []int32
	for _, i := range p.order {
		if p.recs[i].done {
			continue
		}
		// Bases first, so that an OFS_DELTA always points backward.
		chain = append(chain[:0], i)
		for b := p.recs[i].base; b >= 0 && !p.recs[b].done; b = p.recs[b].base {
			chain = append(chain, b)
		}
		for k := len(chain) - 1; k >= 0; k-- {
			if err := ctx.Err(); err != nil {
				return cw.n, err
			}
			if err := em.entry(chain[k]); err != nil {
				return cw.n, err
			}
			written++
		}
	}
	if written != len(p.recs) {
		return cw.n, fmt.Errorf("packwrite: internal error: wrote %d objects of %d", written, len(p.recs))
	}
	sum := cw.h.Sum(nil)
	cw.n += int64(len(sum))
	cw.bw.Write(sum) // a write error is sticky: Flush reports it
	if err := cw.bw.Flush(); err != nil {
		return cw.n, err
	}
	p.stats.Bytes = cw.n
	return cw.n, nil
}

func (em *emitter) entry(i int32) error {
	r := &em.p.recs[i]
	r.done = true
	r.outOff = em.cw.n
	if r.mode == modeMat {
		return em.deflate(r)
	}
	return em.reuse(i, r)
}

func (em *emitter) deflate(r *rec) error {
	t, data, err := em.p.src.ReadWithin(em.ctx, r.id, em.p.lim.MaxObjectBytes, &em.work)
	if err != nil {
		return fmt.Errorf("packwrite: object %s: %w", r.id, err)
	}
	if uint8(t) != r.typ || uint64(len(data)) != r.result {
		return fmt.Errorf("packwrite: object %s changed since the plan: %w", r.id, packfile.ErrCorrupt)
	}
	em.hdr = appendHeader(em.hdr[:0], int(t), uint64(len(data)))
	// A write error is sticky in the buffer and in the deflater: Close reports it.
	em.cw.Write(em.hdr)
	// One deflater serves the whole Write (Write puts it back, reset onto a
	// dummy once); each object restarts it, and that is its only reset.
	if em.zw == nil {
		em.zw = deflaters.Get().(*zlib.Writer)
	}
	em.zw.Reset(em.cw)
	em.zw.Write(data)
	return em.zw.Close()
}

// reuse copies the stored bytes of an entry, with the header rewritten when
// the way it names its base changes, checking the CRC32 the idx holds.
func (em *emitter) reuse(i int32, r *rec) error {
	p := em.p
	e := *p.anchors[r.pack] // a copy shares the anchor's hold on the pack
	e.Offset, e.HeaderLen, e.DataLen = r.off, int(r.hdrLen), r.dataLen
	e.RawEntryInto(&em.sec)
	// One read takes the stored header and, usually, the whole entry: the
	// verifier starts after the header, with the bytes already in its buffer. A
	// short read leaves the CRC wrong, and the stream read below fails.
	n, rerr := io.ReadFull(&em.sec, em.buf)
	hl := min(int(r.hdrLen), n)
	v := &em.v // one reader for the whole Write: no allocation per entry
	*v = vreader{ctx: em.ctx, src: &em.sec, buf: em.buf, pos: hl, end: n, flushed: hl, n: int64(n - hl),
		crc: crc32.ChecksumIEEE(em.buf[:n])}
	if rerr != nil {
		v.srcErr = io.EOF // the section is exhausted: what is buffered is all there is
	}
	em.hdr = em.hdr[:0]
	switch r.mode {
	case modeFull:
		em.hdr = appendHeader(em.hdr, int(r.kind), r.size)
	case modeDelta:
		base := &p.recs[r.base]
		if p.ofs {
			em.hdr = appendHeader(em.hdr, odb.KindOfsDelta, r.size)
			em.hdr = appendOfs(em.hdr, uint64(r.outOff-base.outOff))
		} else {
			em.hdr = appendHeader(em.hdr, odb.KindRefDelta, r.size)
			em.hdr = append(em.hdr, base.id[:]...)
		}
	case modeThin:
		em.hdr = appendHeader(em.hdr, odb.KindRefDelta, r.size)
		bid := p.thinBase[i]
		em.hdr = append(em.hdr, bid[:]...)
	}
	em.cw.Write(em.hdr) // a write error is sticky: the copy below reports it
	v.out = em.cw
	if !p.lim.SkipStreamCheck {
		if err := em.inflate(v, r.size); err != nil {
			return em.fail(r, v, err)
		}
	}
	// after the stream check, only the bytes it consumed are copied
	if err := v.rest(r.dataLen, p.lim.SkipStreamCheck); err != nil {
		return em.fail(r, v, err)
	}
	if v.n != r.dataLen {
		return em.fail(r, v, fmt.Errorf("read %d of %d stored bytes", v.n, r.dataLen))
	}
	if v.crc != r.crc {
		return em.fail(r, v, fmt.Errorf("CRC32 %08x, the index says %08x", v.crc, r.crc))
	}
	return nil
}

// inflate checks that the stored stream is a zlib stream of exactly size bytes.
func (em *emitter) inflate(v *vreader, size uint64) error {
	zr := inflaters.Get().(io.ReadCloser)
	defer putInflater(zr)
	// A bad header is the reader's sticky error: the copy below returns it.
	zr.(zlib.Resetter).Reset(v, nil)
	n, err := io.Copy(io.Discard, io.LimitReader(zr, int64(min(size, 1<<62))+1))
	if err != nil {
		return err
	}
	if uint64(n) != size {
		return fmt.Errorf("inflates to %d bytes, the header says %d", n, size)
	}
	return nil
}

func (em *emitter) fail(r *rec, v *vreader, err error) error {
	if v.outErr != nil {
		return v.outErr // the client's connection, not the pack
	}
	if ctxErr(err) {
		return err
	}
	return fmt.Errorf("packwrite: object %s: stored entry: %w", r.id, damage(err))
}

// damage marks err as damage of the stored data, whatever it was.
func damage(err error) error {
	return fmt.Errorf("%w: %w", packfile.ErrCorrupt, err)
}
