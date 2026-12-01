package packfile

import (
	"bytes"
	"testing"
)

// structuredPack builds a pack from a fuzzed program, deflating every entry
// with the real zlib writer, so the fuzzer's bytes steer the structure (types,
// bases, announced sizes) instead of being stopped at the first inflate error.
//
// Program format, repeated: op, n, then n payload bytes (n clipped to what is
// left). op&7 picks the entry kind; op>>3&3 skews the announced size (0 honest,
// 1 one short, 2 one long, 3 zero); op>>5 picks the delta base.
func structuredPack(prog []byte) []byte {
	var body []byte
	var offs []int64
	var ids []ID
	hdrLen := int64(12)
	count := 0
	for len(prog) >= 2 && count < 40 {
		op, n := prog[0], int(prog[1])
		prog = prog[2:]
		n = min(n, len(prog))
		payload := prog[:n]
		prog = prog[n:]

		kind := int(op & 7)
		announced := len(payload)
		switch op >> 3 & 3 {
		case 1:
			announced--
		case 2:
			announced++
		case 3:
			announced = 0
		}
		announced = max(announced, 0)
		off := hdrLen + int64(len(body))
		var e []byte
		switch kind {
		case 0, 1, 2, 3: // commit, tree, blob, tag
			typ := []int{1, 2, 3, 4}[kind]
			e = append(entryHeader(typ, announced), zdeflate(payload)...)
			ids = append(ids, hashObject(Type(typ), payload))
		case 4: // OFS_DELTA against an earlier entry, or a bad distance
			e = entryHeader(typeOfsDelta, announced)
			if len(offs) > 0 {
				e = append(e, ofsBytes(off-offs[int(op>>5)%len(offs)])...)
			} else {
				e = append(e, ofsBytes(off+1)...)
			}
			e = append(e, zdeflate(payload)...)
			ids = append(ids, ID{})
		case 5: // REF_DELTA against an earlier id, the store's base, or nothing
			var ref ID
			switch {
			case op>>5 == 0:
				ref = blobID([]byte("a base the fuzzer may name"))
			case len(ids) > 0:
				ref = ids[int(op>>5)%len(ids)]
			}
			e = append(append(entryHeader(typeRefDelta, announced), ref[:]...), zdeflate(payload)...)
			ids = append(ids, ID{})
		case 6: // a delta whose payload is a well-formed insert, so it resolves
			res := payload
			d := insertDelta(0, res)
			if len(offs) > 0 {
				e = append(entryHeader(typeOfsDelta, len(d)), ofsBytes(off-offs[0])...)
			} else {
				e = entryHeader(typeRefDelta, len(d))
				ref := blobID([]byte("a base the fuzzer may name"))
				e = append(e, ref[:]...)
			}
			e = append(e, zdeflate(d)...)
			ids = append(ids, ID{})
		default: // an entry type the format does not define
			e = append(entryHeader(5+int(op>>5&1)*2, announced), zdeflate(payload)...)
			ids = append(ids, ID{})
		}
		offs = append(offs, off)
		body = append(body, e...)
		count++
	}
	return withTrailer(append(packHeader(uint32(count)), body...))
}

func structuredSeeds() [][]byte {
	ident := "A U Thor <a@b.c> 1700000000 +0100"
	zero := "0000000000000000000000000000000000000000"
	commit := "tree " + zero + "\nauthor " + ident + "\ncommitter " + ident + "\n\nm\n"
	seed := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	ent := func(op byte, p string) []byte { return append([]byte{op, byte(len(p))}, p...) }
	return [][]byte{
		seed(ent(2, "alpha")),
		seed(ent(2, "alpha"), ent(4, "x"), ent(6, "tail")),
		seed(ent(0, commit), ent(1, "100644 a\x00"+zero[:20]), ent(3, "object "+zero+"\ntype commit\ntag t\n")),
		seed(ent(2, "alpha"), ent(2|1<<3, "beta"), ent(2|2<<3, "gamma"), ent(2|3<<3, "delta")),
		seed(ent(5, "payload"), ent(5|1<<5, "payload"), ent(7, "x"), ent(7|1<<5, "x")),
	}
}

func FuzzIndexStructured(f *testing.F) {
	for _, s := range structuredSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, prog []byte) { runIndex(t, structuredPack(prog)) })
}

func TestStructuredPackIsWellFormed(t *testing.T) {
	// An honest program indexes: the generator does build packs.
	prog := append([]byte{2, 5}, "alpha"...)
	res, _, err := index(t, structuredPack(prog), fuzzStore, fuzzLimits)
	if err != nil || res.Objects != 1 {
		t.Fatalf("honest program: %v %+v", err, res)
	}
	// A skewed size is refused as corrupt, not as anything else.
	prog = append([]byte{2 | 1<<3, 5}, "alpha"...)
	if _, _, err := index(t, structuredPack(prog), fuzzStore, fuzzLimits); err == nil {
		t.Fatal("size skew accepted")
	}
}
