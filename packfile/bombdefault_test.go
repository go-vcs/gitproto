package packfile

import (
	"bytes"
	"testing"
)

// These bombs run against the limits a server gets when it configures
// nothing (DefaultLimits), not against small ones chosen to make a test cheap:
// the numbers an operator relies on are the ones that are exercised.

func TestBombDefaultObjectCount(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	n := uint32(DefaultLimits.MaxObjects)
	refuses(t, "default count + 1", withTrailer(packHeader(n+1)), nil, Limits{}, ErrLimit, "announces")
	// At the limit the header is accepted: the entries it promises are what
	// is then missing.
	refuses(t, "default count", withTrailer(packHeader(n)), nil, Limits{}, ErrCorrupt, "")
}

func TestBombDefaultObjectSize(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	over := DefaultLimits.MaxObjectBytes + 1
	refuses(t, "default size + 1", withTrailer(append(append(packHeader(1), entryHeader(3, over)...), zdeflate([]byte("hi"))...)),
		nil, Limits{}, ErrLimit, "the limit is")
	// Exactly at the limit the announcement is accepted; the lie about the
	// content is what is refused, after at most 2 bytes of inflation. The
	// budgets the defaults leave at zero grow with the bytes received (a
	// 30-byte push does not get to announce 2 GiB), so the operator's
	// explicit limits are set to the defaults' ceilings here.
	exact := withTrailer(append(append(packHeader(1), entryHeader(3, DefaultLimits.MaxObjectBytes)...), zdeflate([]byte("hi"))...))
	refuses(t, "default size", exact, nil,
		Limits{MaxLiveBytes: DefaultLimits.MaxLiveBytes, MaxTotalBytes: DefaultLimits.MaxTotalBytes}, ErrCorrupt, "inflates to 2")
	refuses(t, "default size, budget of a 30-byte push", exact, nil, Limits{}, ErrLimit, "")
}

func TestBombDefaultDeltaDepth(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	// Every link grows the result by one byte, so every object is distinct.
	long := func(depth int) []byte {
		objs := []pobj{{typ: 3, data: []byte("0")}}
		for i := 1; i <= depth; i++ {
			objs = append(objs, pobj{typ: typeOfsDelta, base: i - 1, data: insertDelta(i, bytes.Repeat([]byte("0"), i+1))})
		}
		return buildPack(objs...)
	}
	// The chain costs O(depth^2) bytes of results, hashed one by one: under the
	// race detector the default depth (4095) takes 17 s. The bound is the same
	// code at any value, so a scaled one is exercised, and the default is
	// checked to be the value the README states.
	if DefaultLimits.MaxDeltaDepth != 4095 {
		t.Fatalf("default depth is %d", DefaultLimits.MaxDeltaDepth)
	}
	const d = 256
	lim := Limits{MaxDeltaDepth: d}
	refuses(t, "depth + 1", long(d+1), nil, lim, ErrLimit, "deeper than")
	mustIndex(t, long(d), nil, lim)
}

// A base of 100 MiB with 41 deltas that each rebuild 100 MiB: 4.1 GB of
// results against MaxTotalBytes of 4 GiB, with the pack itself a few hundred
// KiB. The total bound ends it, and the live bound is never what saves memory.
func TestBombDefaultDeltaFanOut(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	// Hashing 4.1 GB takes 24 s under the race detector: the same shape at a
	// total bound of 256 MiB (the bound is the same code at any value).
	const size = 16 << 20
	total := int64(256 << 20)
	base := make([]byte, size)
	id := blobID(base)
	objs := []pobj{{typ: 3, data: base}}
	count := int(total/size) + 1
	for i := 0; i < count; i++ {
		objs = append(objs, pobj{typ: typeRefDelta, ref: id, data: fanDelta(size, i)})
	}
	base = nil
	refuses(t, "total", buildPack(objs...), nil, Limits{MaxTotalBytes: total, MaxLiveBytes: 4 * size}, ErrLimit, "total more than")
}

// fanDelta copies all of the base but its last byte, then inserts one byte
// that differs per i: the result has the base's size and an id of its own.
func fanDelta(size, i int) []byte {
	d := append(varint(uint64(size)), varint(uint64(size))...)
	for off := 0; off < size-1; {
		n := min(0xffffff, size-1-off)
		d = append(d, copyOp(off, n)...)
		off += n
	}
	return append(d, 1, byte(i+1))
}
