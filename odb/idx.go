package odb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/go-vcs/gitproto/packfile"
)

// idx is a parsed, fully validated pack index version 2 (gitformat-pack,
// "Idx v2"): magic \377tOc, version 2, a 256-entry fanout, the sorted names,
// one CRC32 per object, the 4-byte offsets (MSB set: the low 31 bits index the
// 8-byte table), the 8-byte table, the pack checksum and the idx checksum.
type idx struct {
	data    []byte
	n       int
	fan     [256]uint32
	names   int // byte offset of the name table
	off32   int
	off64   int
	nLarge  int
	packSum [20]byte
}

const (
	idxHeader = 8 + 256*4
	idxTail   = 40
	// A pack is "PACK", a version and a count (12 bytes), then entries, then
	// a 20-byte checksum.
	packHeader  = 12
	packTrailer = 20
)

var idxMagic = [4]byte{0xff, 't', 'O', 'c'}

// parseIdx validates an idx v2 against the size of the pack it indexes. It
// refuses (never repairs): version 1 (ErrUnsupported), a non-monotone fanout, a
// size that does not match the object count, unsorted or misplaced names, a
// large-offset index out of range, and any offset outside the pack's entries.
// Every table is checked once here, so lookups index without further checks.
func parseIdx(data []byte, packSize int64) (*idx, error) {
	if len(data) < 4 || !bytes.Equal(data[:4], idxMagic[:]) {
		return nil, fmt.Errorf("%w: pack index version 1 (no \\377tOc magic)", ErrUnsupported)
	}
	if len(data) < idxHeader+idxTail {
		return nil, corrupt("idx of %d bytes is shorter than its fixed tables", len(data))
	}
	if v := binary.BigEndian.Uint32(data[4:8]); v != 2 {
		return nil, fmt.Errorf("%w: pack index version %d", ErrUnsupported, v)
	}
	x := &idx{data: data}
	prev := uint32(0)
	for i := range x.fan {
		v := binary.BigEndian.Uint32(data[8+4*i:])
		if v < prev {
			return nil, corrupt("idx fanout decreases at %d (%d after %d)", i, v, prev)
		}
		x.fan[i], prev = v, v
	}
	n := int64(x.fan[255])
	// 64-bit arithmetic: n is up to 2^32-1 and must not wrap on a 32-bit int.
	need := int64(idxHeader) + 28*n + idxTail
	if need > int64(len(data)) {
		return nil, corrupt("idx of %d bytes cannot hold %d objects (needs %d)", len(data), n, need)
	}
	extra := int64(len(data)) - need
	if extra%8 != 0 {
		return nil, corrupt("idx size leaves %d bytes, not a whole 8-byte offset table", extra)
	}
	if extra/8 > n {
		return nil, corrupt("idx has %d large offsets for %d objects", extra/8, n)
	}
	x.n = int(n)
	x.nLarge = int(extra / 8)
	x.names = idxHeader
	crc := x.names + 20*x.n
	x.off32 = crc + 4*x.n
	x.off64 = x.off32 + 4*x.n
	copy(x.packSum[:], data[len(data)-idxTail:])

	// Names: strictly increasing, and each in the fanout bucket of its first byte.
	bucket := 0
	for i := 0; i < x.n; i++ {
		name := data[x.names+20*i : x.names+20*i+20]
		for uint32(i) >= x.fan[bucket] {
			bucket++ // fan[255] == n > i, so this stops
		}
		if int(name[0]) != bucket {
			return nil, corrupt("idx name %d starts with %#02x but sits in fanout bucket %#02x", i, name[0], bucket)
		}
		if i > 0 && bytes.Compare(data[x.names+20*(i-1):x.names+20*i], name) >= 0 {
			return nil, corrupt("idx names not strictly increasing at %d", i)
		}
	}
	// Offsets: inside the pack's entry area.
	limit := packSize - packTrailer
	for i := 0; i < x.n; i++ {
		o, err := x.offsetChecked(i)
		if err != nil {
			return nil, err
		}
		if o < packHeader || o >= limit {
			return nil, corrupt("idx offset %d of object %d is outside the pack's entries [%d, %d)", o, i, packHeader, limit)
		}
	}
	return x, nil
}

func (x *idx) offsetChecked(i int) (int64, error) {
	v := binary.BigEndian.Uint32(x.data[x.off32+4*i:])
	if v&0x80000000 == 0 {
		return int64(v), nil
	}
	j := int(v & 0x7fffffff)
	if j >= x.nLarge {
		return 0, corrupt("idx object %d points at large offset %d of %d", i, j, x.nLarge)
	}
	u := binary.BigEndian.Uint64(x.data[x.off64+8*j:])
	if u > math.MaxInt64 {
		return 0, corrupt("idx large offset %d does not fit 63 bits", j)
	}
	return int64(u), nil
}

// offset is the validated offset of the i-th object.
func (x *idx) offset(i int) int64 {
	o, _ := x.offsetChecked(i) // validated by parseIdx
	return o
}

// lookup finds id by binary search inside its fanout bucket.
func (x *idx) lookup(id packfile.ID) (int, bool) {
	b := id[0]
	lo, hi := 0, int(x.fan[b])
	if b > 0 {
		lo = int(x.fan[b-1])
	}
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		c := bytes.Compare(x.data[x.names+20*mid:x.names+20*mid+20], id[:])
		switch {
		case c == 0:
			return mid, true
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return 0, false
}

func (x *idx) id(i int) (id packfile.ID) {
	copy(id[:], x.data[x.names+20*i:])
	return id
}
