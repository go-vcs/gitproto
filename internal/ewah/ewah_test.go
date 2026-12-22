package ewah

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"
)

func randBits(r *rand.Rand, n int) Bits {
	b := NewBits(n)
	mode := r.Intn(4)
	for i := 0; i < n; i++ {
		switch mode {
		case 0: // sparse
			if r.Intn(50) == 0 {
				b.Set(i)
			}
		case 1: // dense
			if r.Intn(50) != 0 {
				b.Set(i)
			}
		case 2: // runs
			if (i/200)%2 == 0 {
				b.Set(i)
			}
		default:
			if r.Intn(2) == 0 {
				b.Set(i)
			}
		}
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 63, 64, 65, 127, 128, 1000, 8672, 70000} {
		for k := 0; k < 8; k++ {
			b := randBits(r, n)
			enc := Encode(b, n)
			used, err := Scan(enc, n)
			if err != nil || used != len(enc) {
				t.Fatalf("n=%d scan: used %d of %d, %v", n, used, len(enc), err)
			}
			got := NewBits(n)
			if used, err = Decode(enc, n, got); err != nil || used != len(enc) {
				t.Fatalf("n=%d decode: used %d of %d, %v", n, used, len(enc), err)
			}
			for i := range b {
				if b[i] != got[i] {
					t.Fatalf("n=%d word %d: %x != %x", n, i, got[i], b[i])
				}
			}
		}
	}
}

func TestBitsOps(t *testing.T) {
	a, b := NewBits(200), NewBits(200)
	a.Set(3)
	a.Set(150)
	b.Set(150)
	b.Set(199)
	o := append(Bits(nil), a...)
	o.Or(b)
	if o.Count() != 3 {
		t.Fatalf("or: %d", o.Count())
	}
	x := append(Bits(nil), a...)
	x.Xor(b)
	if x.Count() != 2 || x.Has(150) || !x.Has(199) {
		t.Fatalf("xor wrong")
	}
	d := append(Bits(nil), a...)
	d.AndNot(b)
	var got []int
	d.Each(func(i int) bool { got = append(got, i); return true })
	if len(got) != 1 || got[0] != 3 {
		t.Fatalf("andnot: %v", got)
	}
	if a.Has(-1) || a.Has(1<<20) {
		t.Fatal("out of range bit reported set")
	}
	n := 0
	o.Each(func(int) bool { n++; return false })
	if n != 1 {
		t.Fatalf("Each did not stop: %d", n)
	}
}

func TestRefusals(t *testing.T) {
	good := Encode(func() Bits { b := NewBits(200); b.Set(5); b.Set(130); return b }(), 200)
	set := func(f func(d []byte)) []byte {
		d := append([]byte(nil), good...)
		f(d)
		return d
	}
	cases := map[string][]byte{
		"short":         good[:5],
		"truncated":     good[:len(good)-1],
		"too many bits": set(func(d []byte) { binary.BigEndian.PutUint32(d, 201) }),
		"words > bytes": set(func(d []byte) { binary.BigEndian.PutUint32(d[4:], 99) }),
		"bad rlw pos":   set(func(d []byte) { binary.BigEndian.PutUint32(d[len(d)-4:], 1) }),
		"huge literals": set(func(d []byte) { binary.BigEndian.PutUint64(d[8:], 1<<33*0x7FFFFFFF) }),
		"huge run":      set(func(d []byte) { binary.BigEndian.PutUint64(d[8:], 1|0xFFFFFFFF<<1) }),
		"bit past count": Encode(func() Bits {
			b := NewBits(192)
			b.Set(130)
			return b
		}(), 130),
	}
	// hand-built streams: nbits, words, then the position of the last RLW
	raw := func(nbits uint32, rlwPos uint32, words ...uint64) []byte {
		d := binary.BigEndian.AppendUint32(nil, nbits)
		d = binary.BigEndian.AppendUint32(d, uint32(len(words)))
		for _, w := range words {
			d = binary.BigEndian.AppendUint64(d, w)
		}
		return binary.BigEndian.AppendUint32(d, rlwPos)
	}
	cases["literal past the words"] = raw(64, 0, 1<<33)
	cases["ones fill past the count"] = raw(70, 0, 1|2<<1)
	cases["no words, rlw at 1"] = raw(0, 1)
	for name, d := range cases {
		noPanic(t, name, func() {
			if _, err := Scan(d, 200); !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s: scan gave %v", name, err)
			}
			if _, err := Decode(d, 200, NewBits(200)); !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s: decode gave %v", name, err)
			}
		})
	}
	noPanic(t, "wrong destination", func() {
		if _, err := Decode(good, 200, NewBits(100)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("wrong destination: %v", err)
		}
	})
	noPanic(t, "empty", func() {
		if _, err := Scan(nil, 200); !errors.Is(err, ErrCorrupt) {
			t.Errorf("empty: %v", err)
		}
	})
	noPanic(t, "words past the bytes", func() {
		d := raw(64, 0, 1<<33)
		binary.BigEndian.PutUint32(d[4:], 3)
		if _, err := Scan(d, 64); !errors.Is(err, ErrCorrupt) {
			t.Errorf("words past the bytes: %v", err)
		}
	})
	noPanic(t, "fill past capacity", func() {
		if _, err := Scan(raw(64, 0, 2<<1), 64); !errors.Is(err, ErrCorrupt) {
			t.Errorf("fill past capacity: %v", err)
		}
	})
	// the same fills are fine when the bit count covers them
	for name, d := range map[string][]byte{"ones": raw(128, 0, 1|2<<1), "zeros": raw(70, 0, 2<<1)} {
		if _, err := Scan(d, 200); err != nil {
			t.Errorf("%s: scan: %v", name, err)
		}
		if _, err := Decode(d, 200, NewBits(200)); err != nil {
			t.Errorf("%s: decode: %v", name, err)
		}
	}
}

// noPanic turns a panic into a failed assertion, so that a guard held only by
// a crash is seen as unheld.
func noPanic(t *testing.T, name string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: panic: %v", name, r)
		}
	}()
	f()
}

func FuzzEWAH(f *testing.F) {
	r := rand.New(rand.NewSource(2))
	for _, n := range []int{0, 1, 64, 130, 700} {
		f.Add(Encode(randBits(r, n), n), uint16(n))
	}
	f.Add([]byte{}, uint16(0))
	f.Add([]byte{0, 0, 0, 64, 0, 0, 0, 1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, uint16(64))
	f.Fuzz(func(t *testing.T, data []byte, maxBits uint16) {
		n := int(maxBits)
		used, err := Scan(data, n)
		got := NewBits(n)
		used2, err2 := Decode(data, n, got)
		if (err == nil) != (err2 == nil) || used != used2 {
			t.Fatalf("scan and decode disagree: %d %v / %d %v", used, err, used2, err2)
		}
		if err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("refusal does not wrap ErrCorrupt: %v", err)
			}
			return
		}
		if used > len(data) {
			t.Fatalf("used %d of %d", used, len(data))
		}
		// what decodes encodes back to the same bits
		nb := int(binary.BigEndian.Uint32(data))
		enc := Encode(got[:Words(nb)], nb)
		back := NewBits(n)
		if _, err := Decode(enc, n, back); err != nil {
			t.Fatalf("re-encoded bitmap refused: %v", err)
		}
		for i := range got {
			if got[i] != back[i] {
				t.Fatalf("word %d differs after a round trip", i)
			}
		}
	})
}
