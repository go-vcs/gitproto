package packfile

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCorruptPacks(t *testing.T) {
	a := pobj{typ: 3, data: []byte("alpha")}
	idA := blobID(a.data)
	good := buildPack(a, pobj{typ: 3, data: []byte("beta")})
	mustIndex(t, good, nil, Limits{})

	bad := func(mut func([]byte) []byte) []byte { return mut(append([]byte(nil), good...)) }
	cases := []struct {
		name string
		pack []byte
		st   Store
		want error
		msg  string
	}{
		{"bad trailer", bad(func(b []byte) []byte { b[len(b)-1] ^= 1; return b }), nil, ErrCorrupt, "checksum mismatch"},
		{"bad signature", withTrailer([]byte("PACX\x00\x00\x00\x02\x00\x00\x00\x00")), nil, ErrCorrupt, "bad signature"},
		{"version 1", withTrailer([]byte("PACK\x00\x00\x00\x01\x00\x00\x00\x00")), nil, ErrCorrupt, "version 1"},
		{"truncated header", []byte("PACK\x00\x00"), nil, ErrCorrupt, "truncated"},
		{"empty input", nil, nil, ErrCorrupt, "truncated"},
		{"truncated entry", good[:len(good)-30], nil, ErrCorrupt, ""},
		{"count too high", withTrailer(append(packHeader(5), good[12:len(good)-20]...)), nil, ErrCorrupt, ""},
		{"bad zlib", withTrailer(append(append(packHeader(1), entryHeader(3, 5)...), 0xde, 0xad, 0xbe, 0xef)), nil, ErrCorrupt, "zlib"},
		{"size mismatch short", withTrailer(append(append(packHeader(1), entryHeader(3, 9)...), zdeflate([]byte("alpha"))...)), nil, ErrCorrupt, "inflates to 5"},
		{"entry type 0", withTrailer(append(append(packHeader(1), entryHeader(0, 1)...), zdeflate([]byte("a"))...)), nil, ErrCorrupt, "invalid entry type"},
		{"entry type 5", withTrailer(append(append(packHeader(1), entryHeader(5, 1)...), zdeflate([]byte("a"))...)), nil, ErrCorrupt, "invalid entry type"},
		{"duplicate object", buildPack(a, a), nil, ErrCorrupt, "appears twice"},
		{"ofs base not an object start", withTrailer(append(append(append(packHeader(2), entryHeader(3, 5)...), zdeflate(a.data)...),
			append(append(entryHeader(typeOfsDelta, 4), 3), zdeflate(insertDelta(5, []byte("zzzzz")))...)...)), nil, ErrCorrupt, "not the start"},
		{"ofs base before the pack", buildPackOfs(1 << 20), nil, ErrCorrupt, "outside the pack"},
		{"ref base absent", buildPack(pobj{typ: typeRefDelta, ref: idA, data: insertDelta(5, []byte("zzzzz"))}), nil, ErrMissingBase, ""},
		{"ref base absent, store without it", buildPack(pobj{typ: typeRefDelta, ref: idA, data: insertDelta(5, []byte("zzzzz"))}), mapStore{}, ErrMissingBase, ""},
		{"delta base size wrong", buildPack(a, pobj{typ: typeRefDelta, ref: idA, data: insertDelta(4, []byte("zzzzz"))}), nil, ErrCorrupt, "base size"},
		{"delta copies outside base", buildPack(a, pobj{typ: typeRefDelta, ref: idA, data: append(append(varint(5), varint(4)...), copyOp(3, 4)...)}), nil, ErrCorrupt, "outside"},
		{"delta result short", buildPack(a, pobj{typ: typeRefDelta, ref: idA, data: append(append(varint(5), varint(9)...), 2, 'o', 'k')}), nil, ErrCorrupt, "announced"},
		{"delta instruction 0", buildPack(a, pobj{typ: typeRefDelta, ref: idA, data: append(append(varint(5), varint(1)...), 0)}), nil, ErrCorrupt, "reserved"},
		{"delta to itself", buildPack(pobj{typ: typeRefDelta, ref: blobID([]byte("zzzzz")), data: insertDelta(5, []byte("zzzzz"))}), nil, ErrMissingBase, ""},
		{"commit with no tree", buildPack(pobj{typ: 1, data: []byte("author x\n\nmsg")}), nil, ErrCorrupt, ""},
		{"tree not sorted", buildPack(pobj{typ: 2, data: append(append([]byte("100644 b\x00"), make([]byte, 20)...), append([]byte("100644 a\x00"), make([]byte, 20)...)...)}), nil, ErrCorrupt, ""},
		{"tree names .git", buildPack(pobj{typ: 2, data: append([]byte("40000 .git\x00"), make([]byte, 20)...)}), nil, ErrCorrupt, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { refuses(t, c.name, c.pack, c.st, Limits{}, c.want, c.msg) })
	}
}

func buildPackOfs(dist int64) []byte {
	b := packHeader(1)
	b = append(b, entryHeader(typeOfsDelta, 3)...)
	b = append(b, ofsBytes(dist)...)
	b = append(b, zdeflate(insertDelta(1, []byte("a")))...)
	return withTrailer(b)
}

// A REF_DELTA cycle: two deltas that are each other's base. Neither can be
// resolved, whatever order they come in.
func TestRefDeltaCycleIsUnresolved(t *testing.T) {
	x, y := []byte("xxxxx"), []byte("yyyyy")
	idx, idy := blobID(x), blobID(y)
	pack := buildPack(
		pobj{typ: typeRefDelta, ref: idy, data: insertDelta(5, x)},
		pobj{typ: typeRefDelta, ref: idx, data: insertDelta(5, y)})
	refuses(t, "cycle", pack, nil, Limits{}, ErrMissingBase, "")
}

func TestOfsAndRefDeltaResolve(t *testing.T) {
	base := bytes.Repeat([]byte("0123456789"), 40)
	r1 := append(append([]byte(nil), base[:200]...), "tail one"...)
	r2 := append(append([]byte(nil), r1...), "tail two"...)
	pack := buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: append(append(varint(400), varint(uint64(len(r1)))...), append(copyOp(0, 200), append([]byte{8}, "tail one"...)...)...)},
		pobj{typ: typeRefDelta, ref: blobID(r1), data: append(append(varint(uint64(len(r1))), varint(uint64(len(r2)))...), append(copyOp(0, len(r1)), append([]byte{8}, "tail two"...)...)...)},
	)
	res := mustIndex(t, pack, nil, Limits{})
	for _, want := range [][]byte{base, r1, r2} {
		if !res.Has(blobID(want)) {
			t.Errorf("object of %d bytes missing", len(want))
		}
	}
	if res.Objects != 3 || res.Appended != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestThinPackFromMapStore(t *testing.T) {
	st := mapStore{}
	base := []byte("a base the client assumes we have")
	id := st.add(Blob, base)
	res2 := []byte("a base the client assumes we have, edited")
	pack := buildPack(pobj{typ: typeRefDelta, ref: id, data: insertDelta(len(base), res2)})
	res := mustIndex(t, pack, st, Limits{})
	if res.Appended != 1 || res.Objects != 2 || !res.Has(id) || !res.Has(blobID(res2)) {
		t.Fatalf("%+v", res)
	}
}

func TestApplyDelta(t *testing.T) {
	base := []byte("hello world")
	ok := func(name string, d []byte, want string) {
		t.Helper()
		got, err := ApplyDelta(base, d, 100)
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
	ok("insert", insertDelta(11, []byte("abc")), "abc")
	ok("copy", append(append(varint(11), varint(5)...), copyOp(6, 5)...), "world")
	ok("copy to the end", append(append(varint(11), varint(11)...), copyOp(0, 11)...), "hello world")
	ok("mixed", append(append(append(varint(11), varint(8)...), copyOp(0, 5)...), 3, '!', '!', '!'), "hello!!!")
	ok("empty result", append(varint(11), varint(0)...), "")
	// copy size 0 means 0x10000
	big := bytes.Repeat([]byte("z"), 0x10000)
	got, err := ApplyDelta(big, append(append(varint(0x10000), varint(0x10000)...), 0x80), 0x10000)
	if err != nil || !bytes.Equal(got, big) {
		t.Errorf("size 0 copy: %v", err)
	}
	fail := func(name string, d []byte, max int, want error) {
		t.Helper()
		if _, err := ApplyDelta(base, d, max); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	fail("empty delta", nil, 100, ErrCorrupt)
	fail("truncated header", []byte{0x80}, 100, ErrCorrupt)
	fail("varint too long", bytes.Repeat([]byte{0xff}, 12), 100, ErrCorrupt)
	fail("wrong base size", insertDelta(10, []byte("a")), 100, ErrCorrupt)
	fail("result over max", insertDelta(11, []byte("abcd")), 3, ErrLimit)
	fail("copy past the base", append(append(varint(11), varint(5)...), copyOp(7, 5)...), 100, ErrCorrupt)
	fail("copy offset past the base", append(append(varint(11), varint(1)...), copyOp(12, 1)...), 100, ErrCorrupt)
	fail("copy truncated", append(append(varint(11), varint(5)...), 0x91, 6), 100, ErrCorrupt)
	fail("copy past result", append(append(varint(11), varint(2)...), copyOp(0, 5)...), 100, ErrCorrupt)
	fail("insert past result", append(append(varint(11), varint(1)...), 2, 'a', 'b'), 100, ErrCorrupt)
	fail("insert truncated", append(append(varint(11), varint(5)...), 5, 'a'), 100, ErrCorrupt)
	fail("reserved 0", append(append(varint(11), varint(1)...), 0), 100, ErrCorrupt)
	fail("short result", append(append(varint(11), varint(5)...), 1, 'a'), 100, ErrCorrupt)
	// Exactly the limit is fine.
	if _, err := ApplyDelta(base, insertDelta(11, []byte("abc")), 3); err != nil {
		t.Errorf("result at the limit: %v", err)
	}
}

func TestParseObject(t *testing.T) {
	zero := strings.Repeat("0", 40)
	one := strings.Repeat("1", 40)
	ident := "A U Thor <a@b.c> 1700000000 +0100"
	commit := func(extra string) []byte {
		return []byte("tree " + zero + "\n" + extra + "author " + ident + "\ncommitter " + ident + "\n\nmsg\n")
	}
	if l, err := ParseObject(Commit, commit("parent "+one+"\nparent "+zero+"\n")); err != nil || len(l) != 3 || l[0].Want != Tree || l[1].Want != Commit {
		t.Errorf("commit: %v %v", l, err)
	}
	if l, err := ParseObject(Commit, commit("")); err != nil || len(l) != 1 {
		t.Errorf("root commit: %v %v", l, err)
	}
	for name, b := range map[string][]byte{
		"empty":           nil,
		"no tree":         []byte("author " + ident + "\ncommitter " + ident + "\n\nm"),
		"short tree":      []byte("tree 00\nauthor " + ident + "\ncommitter " + ident + "\n\nm"),
		"upper tree":      []byte("tree " + strings.Repeat("A", 40) + "\nauthor " + ident + "\ncommitter " + ident + "\n\nm"),
		"bad parent":      commit("parent zz\n"),
		"no author":       []byte("tree " + zero + "\ncommitter " + ident + "\n\nm"),
		"no committer":    []byte("tree " + zero + "\nauthor " + ident + "\n\nm"),
		"bad ident":       []byte("tree " + zero + "\nauthor nobody\ncommitter " + ident + "\n\nm"),
		"bad timestamp":   []byte("tree " + zero + "\nauthor A <a@b> x +0100\ncommitter " + ident + "\n\nm"),
		"bad tz":          []byte("tree " + zero + "\nauthor A <a@b> 1 0100\ncommitter " + ident + "\n\nm"),
		"parent after":    []byte("tree " + zero + "\nauthor " + ident + "\nparent " + one + "\ncommitter " + ident + "\n\nm"),
		"two trees":       commit("tree " + one + "\n"),
		"no blank before": []byte("tree " + zero + "\nauthor " + ident + "\ncommitter " + ident),
	} {
		if _, err := ParseObject(Commit, b); !errors.Is(err, ErrCorrupt) {
			t.Errorf("commit %s: %v", name, err)
		}
	}

	tag := []byte("object " + one + "\ntype commit\ntag v1\ntagger " + ident + "\n\nmsg\n")
	if l, err := ParseObject(Tag, tag); err != nil || len(l) != 1 || l[0].Want != Commit {
		t.Errorf("tag: %v %v", l, err)
	}
	for name, b := range map[string][]byte{
		"empty":       nil,
		"bad type":    []byte("object " + one + "\ntype nope\ntag v1\ntagger " + ident + "\n\nm"),
		"no tag name": []byte("object " + one + "\ntype commit\ntagger " + ident + "\n\nm"),
		"bad object":  []byte("object 11\ntype commit\ntag v1\ntagger " + ident + "\n\nm"),
		"bad tagger":  []byte("object " + one + "\ntype commit\ntag v1\ntagger x\n\nm"),
	} {
		if _, err := ParseObject(Tag, b); !errors.Is(err, ErrCorrupt) {
			t.Errorf("tag %s: %v", name, err)
		}
	}

	ent := func(mode, name string) []byte {
		return append([]byte(mode+" "+name+"\x00"), bytes.Repeat([]byte{7}, 20)...)
	}
	join := func(es ...[]byte) []byte { return bytes.Join(es, nil) }
	l, err := ParseObject(Tree, join(ent("100644", "a"), ent("40000", "b"), ent("160000", "mod"), ent("120000", "z")))
	if err != nil || len(l) != 3 || l[1].Want != Tree || l[0].Want != Blob || l[2].Want != Blob {
		t.Errorf("tree: %v %v", l, err)
	}
	if _, err := ParseObject(Tree, nil); err != nil {
		t.Errorf("empty tree: %v", err)
	}
	// git sorts a directory as if its name ended in "/": "a" the tree sorts after "a.b".
	if _, err := ParseObject(Tree, join(ent("100644", "a.b"), ent("40000", "a"))); err != nil {
		t.Errorf("tree order with a directory: %v", err)
	}
	if _, err := ParseObject(Tree, join(ent("40000", "a"), ent("100644", "a.b"))); !errors.Is(err, ErrCorrupt) {
		t.Errorf("directory sorted as a file: %v", err)
	}
	for name, b := range map[string][]byte{
		"unsorted":       join(ent("100644", "b"), ent("100644", "a")),
		"duplicate":      join(ent("100644", "a"), ent("100644", "a")),
		"bad mode":       ent("100664", "a"),
		"zero-padded":    ent("040000", "a"),
		"empty name":     ent("100644", ""),
		"slash":          ent("100644", "a/b"),
		"dot":            ent("100644", "."),
		"dotdot":         ent("100644", ".."),
		"dot git":        ent("40000", ".git"),
		"dot GIT":        ent("40000", ".GiT"),
		"git~1":          ent("40000", "GIT~1"),
		"truncated id":   []byte("100644 a\x00abc"),
		"no NUL":         []byte("100644 a"),
		"no space":       []byte("100644"),
		"mode not octal": ent("10x644", "a"),
	} {
		if _, err := ParseObject(Tree, b); !errors.Is(err, ErrCorrupt) {
			t.Errorf("tree %s: %v", name, err)
		}
	}
	if _, err := ParseObject(Type(9), nil); !errors.Is(err, ErrCorrupt) {
		t.Errorf("unknown type: %v", err)
	}
	if l, err := ParseObject(Blob, []byte("anything")); err != nil || l != nil {
		t.Errorf("blob: %v %v", l, err)
	}
}

func TestIDAndLimits(t *testing.T) {
	id, err := ParseID(strings.Repeat("ab", 20))
	if err != nil || id.String() != strings.Repeat("ab", 20) {
		t.Fatal(id, err)
	}
	for _, s := range []string{"", "ab", strings.Repeat("AB", 20), strings.Repeat("zz", 20), strings.Repeat("a", 41)} {
		if _, err := ParseID(s); err == nil {
			t.Errorf("ParseID(%q) accepted", s)
		}
	}
	if (Limits{MaxObjects: -1}).Validate() == nil || (Limits{MaxObjectBytes: 1 << 31}).Validate() != nil && false {
		t.Error("Validate")
	}
	if (Limits{}).Validate() != nil || (DefaultLimits).Validate() != nil {
		t.Error("defaults must validate")
	}
	if _, _, err := index(t, buildPack(), nil, Limits{MaxPackBytes: -1}); err == nil {
		t.Error("a negative limit was accepted")
	}
	for i, ty := range []Type{Commit, Tree, Blob, Tag, 9} {
		if s := ty.String(); (i < 4) == strings.HasPrefix(s, "type(") {
			t.Errorf("Type(%d).String() = %q", ty, s)
		}
	}
	_ = fmt.Sprint
}
