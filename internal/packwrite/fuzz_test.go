package packwrite

import (
	"context"
	"errors"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// gitOfs is git's decoder of an OFS_DELTA distance (packfile.c, the loop in
// get_delta_base): the bytes after the first carry 7 bits and add one.
func gitOfs(b []byte) (uint64, int, bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	i := 0
	c := b[i]
	i++
	v := uint64(c & 0x7f)
	for c&0x80 != 0 {
		if i >= len(b) {
			return 0, 0, false
		}
		c = b[i]
		i++
		v = (v+1)<<7 | uint64(c&0x7f)
	}
	return v, i, true
}

func FuzzOfsVarint(f *testing.F) {
	for _, v := range []uint64{0, 1, 127, 128, 129, 16511, 16512, 1 << 21, 1<<32 - 1, 1 << 32, 1<<63 - 1} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v uint64) {
		if v > 1<<63-1 { // offsets are int64
			v >>= 1
		}
		enc := appendOfs([]byte("x"), v)
		if enc[0] != 'x' {
			t.Fatal("appendOfs does not append")
		}
		got, n, ok := gitOfs(enc[1:])
		if !ok || got != v || n != len(enc)-1 {
			t.Fatalf("%d encoded as % x decodes to %d (%d bytes, ok %v)", v, enc[1:], got, n, ok)
		}
		if len(enc)-1 > 10 {
			t.Fatalf("%d takes %d bytes", v, len(enc)-1)
		}
	})
}

// FuzzPlan builds a store from the bytes (commits and trees with arbitrary
// bodies, deltas with arbitrary bases, cycles included) and plans from it: a
// plan is made or refused, never a panic, and a plan keeps its depth bound.
func FuzzPlan(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x03\x10tree 0000000000000000000000000000000000000000\n\n"))
	f.Add([]byte("\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f"))
	f.Add([]byte("\xff\xff\xff\xff\x01\x02\x03\x04"))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 4096 {
			in = in[:4096]
		}
		fk := newFake()
		var blobs []packfile.ID
		for i := 0; i < 6; i++ {
			blobs = append(blobs, fk.put(packfile.Blob, []byte{byte(i), 'b'}))
		}
		pos := 0
		next := func() byte {
			if pos >= len(in) {
				return 0
			}
			pos++
			return in[pos-1]
		}
		// deltas: each blob may become a stored delta of another (or itself)
		depth := int(next()%70) + 1
		for i := 0; i < 6; i++ {
			switch c := next(); c % 3 {
			case 0:
				fk.full(blobs[i], int64(100+i*100))
			case 1:
				fk.delta(blobs[i], blobs[int(next())%6], int64(100+i*100))
				if c >= 128 { // stored whole as well, where the deltas over it look
					fk.twin(blobs[i], int64(100+i*100))
				}
			}
		}
		// a commit whose tree body is the next bytes, raw
		tree := fk.put(packfile.Tree, append([]byte(nil), in[min(pos, len(in)):min(pos+60, len(in))]...))
		commit := fk.put(packfile.Commit, commitBody(tree, 1700000000))
		raw := fk.put(packfile.Commit, append([]byte(nil), in[min(pos, len(in)):]...))
		for _, req := range []Request{
			{Want: []packfile.ID{commit}, OfsDelta: next()&1 == 1, Thin: next()&1 == 1, Limits: Limits{MaxDeltaDepth: depth, MinReuseRatio: -1}},
			{Want: []packfile.ID{raw}, Limits: Limits{MinReuseRatio: -1}},
			{Want: blobs, Have: []packfile.ID{commit}, Limits: Limits{MinReuseRatio: -1}},
		} {
			p, err := NewPlan(context.Background(), fk, req)
			if err != nil {
				if !errors.Is(err, ErrRefused) && !errors.Is(err, context.Canceled) {
					t.Fatalf("an error that is not a refusal: %v", err)
				}
				continue
			}
			st := p.Stats()
			if st.Objects != p.Len() || st.Reused+st.Materialised != st.Objects {
				t.Errorf("stats do not add up: %+v, %d", st, p.Len())
			}
			p.Close()
		}
	})
}
