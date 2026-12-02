package odb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// threeIdx is a valid idx over three objects of one pack (size returned).
func threeIdx(t testing.TB) (ix []byte, packSize int64, ids []packfile.ID, offs []int64) {
	t.Helper()
	p := newPB()
	p.base(packfile.Blob, []byte("one"))
	p.base(packfile.Blob, []byte("two"))
	p.base(packfile.Blob, []byte("three"))
	pk := p.bytes()
	return buildIdx(p.ids, p.offs, pk[len(pk)-20:]), int64(len(pk)), p.ids, p.offs
}

func TestParseIdxValid(t *testing.T) {
	ix, size, ids, offs := threeIdx(t)
	x, err := parseIdx(ix, size)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		j, ok := x.lookup(id)
		if !ok || x.id(j) != id {
			t.Fatalf("lookup %s", id)
		}
		_ = i
	}
	for i := range ids {
		j, _ := x.lookup(ids[i])
		if x.offset(j) != offs[i] {
			t.Fatalf("offset %d = %d, want %d", i, x.offset(j), offs[i])
		}
	}
	var absent packfile.ID
	if _, ok := x.lookup(absent); ok {
		t.Fatal("absent id found")
	}
	absent[0] = 0xff
	if _, ok := x.lookup(absent); ok {
		t.Fatal("absent id found")
	}
}

func put32(b []byte, off int, v uint32) { binary.BigEndian.PutUint32(b[off:], v) }

func TestParseIdxRefusals(t *testing.T) {
	ix, size, _, _ := threeIdx(t)
	n := 3
	names := 8 + 1024
	off32 := names + 24*n
	off64 := off32 + 4*n
	mut := func(f func(b []byte) []byte) []byte {
		return f(append([]byte(nil), ix...))
	}
	cases := []struct {
		name string
		ix   []byte
		size int64
		want error
	}{
		{"v1 (no magic)", mut(func(b []byte) []byte { b[0] = 0; return b }), size, ErrUnsupported},
		{"empty", nil, size, ErrUnsupported},
		{"version 3", mut(func(b []byte) []byte { b[7] = 3; return b }), size, ErrUnsupported},
		{"short", ix[:100], size, packfile.ErrCorrupt},
		{"fanout decreases", mut(func(b []byte) []byte { put32(b, 8, 5); return b }), size, packfile.ErrCorrupt},
		{"more objects than the idx holds", mut(func(b []byte) []byte { put32(b, 8+4*255, 4); return b }), size, packfile.ErrCorrupt},
		{"offset table not whole", mut(func(b []byte) []byte {
			return append(b[:len(b)-40], append(make([]byte, 4), b[len(b)-40:]...)...)
		}), size, packfile.ErrCorrupt},
		{"too many large offsets", mut(func(b []byte) []byte {
			return append(b[:len(b)-40], append(make([]byte, 8*4), b[len(b)-40:]...)...)
		}), size, packfile.ErrCorrupt},
		{"name in the wrong bucket", mut(func(b []byte) []byte {
			// every name moves to bucket 0xff: its first byte no longer matches
			for i := 0; i < n; i++ {
				b[names+20*i] ^= 0x80
			}
			return b
		}), size, packfile.ErrCorrupt},
		{"offset below the header", mut(func(b []byte) []byte { put32(b, off32, 11); return b }), size, packfile.ErrCorrupt},
		{"offset at the trailer", mut(func(b []byte) []byte { put32(b, off32, uint32(size-20)); return b }), size, packfile.ErrCorrupt},
		{"large index out of range", mut(func(b []byte) []byte { put32(b, off32, 0x80000000); return b }), size, packfile.ErrCorrupt},
	}
	_ = off64
	for _, c := range cases {
		if _, err := parseIdx(c.ix, c.size); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	// the boundaries are inclusive/exclusive exactly
	for _, o := range []int64{12, size - 21} {
		b := append([]byte(nil), ix...)
		put32(b, off32, uint32(o))
		if _, err := parseIdx(b, size); err != nil {
			t.Errorf("offset %d refused: %v", o, err)
		}
	}
}

func TestParseIdxNames(t *testing.T) {
	// three ids in one bucket, written in order, then out of order and equal
	mk := func(order [3]int) []byte {
		var ids [3]packfile.ID
		for i := range ids {
			ids[i][0], ids[i][19] = 0x10, byte(i+1)
		}
		ix := buildIdx(ids[:], []int64{12, 13, 14}, make([]byte, 20))
		names := 8 + 1024
		c := append([]byte(nil), ix...)
		for i, o := range order {
			copy(c[names+20*i:], ids[o][:])
		}
		return c
	}
	if _, err := parseIdx(mk([3]int{0, 1, 2}), 100); err != nil {
		t.Fatal(err)
	}
	for _, o := range [][3]int{{1, 0, 2}, {0, 0, 2}, {0, 2, 2}} {
		if _, err := parseIdx(mk(o), 100); !errors.Is(err, packfile.ErrCorrupt) {
			t.Errorf("order %v: %v", o, err)
		}
	}
}

func TestParseIdxLargeOffsets(t *testing.T) {
	ids := []packfile.ID{{1}, {2}, {3}}
	big := int64(1<<31 + 100)
	ix := buildIdx(ids, []int64{12, big, big + 50}, make([]byte, 20))
	size := big + 4096
	x, err := parseIdx(ix, size)
	if err != nil {
		t.Fatal(err)
	}
	if x.nLarge != 2 {
		t.Fatalf("nLarge = %d", x.nLarge)
	}
	for i, want := range []int64{12, big, big + 50} {
		if got := x.offset(i); got != want {
			t.Fatalf("offset %d = %d, want %d", i, got, want)
		}
	}
	// a large offset past the pack, and past 63 bits
	off64 := 8 + 1024 + 24*3 + 4*3
	if _, err := parseIdx(ix, big+60); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("large offset past the pack: %v", err)
	}
	b := append([]byte(nil), ix...)
	binary.BigEndian.PutUint64(b[off64:], 1<<63)
	if _, err := parseIdx(b, size); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("large offset above 63 bits: %v", err)
	}
	if !bytes.Equal(ix[:4], idxMagic[:]) {
		t.Fatal("magic")
	}
}
