package odb

import (
	"io"
	"sync"
)

// A pack is read in many small pieces (an entry header, one stored entry, one
// tree) that lie close together, and each pread is a system call. The pack's
// ReadAt keeps a few fixed blocks of the file, so neighbours cost one call.
// A pack file never changes once written (a replaced one is a new pack, see
// packCurrent), so a cached block never goes stale.
const (
	blockSize  = 32 << 10
	blockSlots = 512
)

type blockCache struct {
	mu    sync.Mutex
	tag   [blockSlots]int64 // block number + 1 held by the slot; 0 = empty
	valid [blockSlots]int   // bytes of the slot that the file holds
	data  [blockSlots][]byte
}

// ReadAt implements io.ReaderAt for the pack file, through the block cache.
// A request of a block or more goes straight to the file.
func (p *pack) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if !p.cached || len(b) >= blockSize {
		return sys.readAt(p.f, b, off)
	}
	n := 0
	for n < len(b) {
		blk := (off + int64(n)) / blockSize
		in := int((off + int64(n)) - blk*blockSize)
		avail, err := p.block(blk, b[n:], in)
		n += avail
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// block copies from block blk, starting in bytes into it, as much of dst as it
// holds; reaching the end of the file gives io.EOF.
func (p *pack) block(blk int64, dst []byte, in int) (int, error) {
	c := &p.cache
	slot := int(blk % blockSlots)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tag[slot] != blk+1 {
		if c.data[slot] == nil {
			c.data[slot] = make([]byte, blockSize)
		}
		// The slot is invalid while it is refilled: a failed read leaves it empty.
		c.tag[slot] = 0
		got, err := sys.readAt(p.f, c.data[slot], blk*blockSize)
		if err != nil && err != io.EOF {
			return 0, err
		}
		c.tag[slot], c.valid[slot] = blk+1, got
	}
	if in >= c.valid[slot] {
		return 0, io.EOF
	}
	// A short copy is not an error here: ReadAt asks again for the rest, and the
	// next block (or this one, past its valid bytes) answers io.EOF.
	return copy(dst, c.data[slot][in:c.valid[slot]]), nil
}
