package packfile

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var fuzzLimits = Limits{
	MaxObjects: 64, MaxPackBytes: 1 << 20, MaxObjectBytes: 1 << 20, MaxTotalBytes: 4 << 20,
	MaxDeltaDepth: 16, MaxLiveBytes: 8 << 20, MaxLinks: 1024, Timeout: 20 * time.Second,
}

// fuzzStore is a fixed in-memory store, so thin packs reach the base code.
var fuzzStore = func() mapStore {
	s := mapStore{}
	s.add(Blob, []byte("a base the fuzzer may name"))
	return s
}()

// thinSeeds are packs of three or more entries that complete a thin pack from
// fuzzStore (appendBase) and chain deltas on it, so the fuzzer starts inside
// the code that the two-entry seeds never reach.
func thinSeeds() [][]byte {
	base := []byte("a base the fuzzer may name")
	baseID := blobID(base)
	r1 := []byte("first result on the thin base")
	r2 := []byte("second result, on the first")
	return [][]byte{
		buildPack(
			pobj{typ: typeRefDelta, ref: baseID, data: insertDelta(len(base), r1)},
			pobj{typ: typeRefDelta, ref: blobID(r1), data: insertDelta(len(r1), r2)},
			pobj{typ: 3, data: []byte("a blob")},
		),
		buildPack(
			pobj{typ: 3, data: []byte("a blob")},
			pobj{typ: typeRefDelta, ref: baseID, data: insertDelta(len(base), r1)},
			pobj{typ: typeOfsDelta, base: 1, data: insertDelta(len(r1), r2)},
			pobj{typ: typeRefDelta, ref: baseID, data: insertDelta(len(base), r2)},
		),
	}
}

// FuzzIndex feeds raw bytes: the header, count and trailer checks are what it
// reaches.
func FuzzIndex(f *testing.F) {
	for _, s := range append(indexSeeds(), thinSeeds()...) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) { runIndex(t, b) })
}

// FuzzIndexBody recomputes the header's object count and the SHA-1 trailer
// around the fuzzed entries, so the fuzzer reaches the inflate, delta and
// object-parsing code instead of stopping at "checksum mismatch".
func FuzzIndexBody(f *testing.F) {
	for _, s := range indexSeeds() {
		f.Add(uint8(2), s[12:len(s)-20])
	}
	for i, s := range thinSeeds() {
		f.Add(uint8(3+i), s[12:len(s)-20])
	}
	f.Fuzz(func(t *testing.T, n uint8, body []byte) {
		runIndex(t, withTrailer(append(packHeader(uint32(n)), body...)))
	})
}

// FuzzIndexAgentd replays the corpus of go-vcs/agentd's FuzzParsePack
// (agentd#14, 160 inputs found against its ParsePack): the first byte is the
// object count, the rest the entries, the trailer is recomputed.
func FuzzIndexAgentd(f *testing.F) {
	for _, s := range indexSeeds() {
		f.Add(append([]byte{2}, s[12:len(s)-20]...))
	}
	for i, s := range thinSeeds() {
		f.Add(append([]byte{byte(3 + i)}, s[12:len(s)-20]...))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		runIndex(t, withTrailer(append(packHeader(uint32(data[0])), data[1:]...)))
		runIndex(t, data)
	})
}

func runIndex(t *testing.T, pack []byte) {
	t.Helper()
	dir := t.TempDir()
	res, err := Index(t.Context(), bytes.NewReader(pack), dir, fuzzStore, fuzzLimits)
	left, _ := os.ReadDir(dir)
	if err != nil {
		if len(left) != 0 {
			t.Fatalf("refused (%v) but left %d file(s)", err, len(left))
		}
		return
	}
	if len(left) != 2 || res.Objects != len(res.Types) {
		t.Fatalf("accepted with %d file(s), %+v", len(left), res)
	}
	// What was accepted is what was stored: every id is recomputed on read-back.
	again, err := Index(t.Context(), mustOpen(t, res.PackPath), t.TempDir(), fuzzStore, fuzzLimits)
	if err != nil || again.Checksum != res.Checksum || again.Objects != res.Objects {
		t.Fatalf("re-indexing the stored pack: %v", err)
	}
}

func mustOpen(t *testing.T, p string) *os.File {
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func FuzzApplyDelta(f *testing.F) {
	f.Add([]byte("hello world"), insertDelta(11, []byte("abc")))
	f.Add([]byte("hello world"), append(append(varint(11), varint(5)...), copyOp(6, 5)...))
	f.Fuzz(func(t *testing.T, base, delta []byte) {
		out, err := ApplyDelta(base, delta, 1<<16)
		if err == nil {
			bs, rs, _, herr := deltaHeader(delta)
			if herr != nil || bs != uint64(len(base)) || rs != uint64(len(out)) {
				t.Fatalf("accepted a delta whose header disagrees: %v", herr)
			}
		}
	})
}

func FuzzParseObject(f *testing.F) {
	ident := "A U Thor <a@b.c> 1700000000 +0100"
	f.Add(uint8(Commit), []byte("tree "+fmt.Sprintf("%040d", 0)+"\nauthor "+ident+"\ncommitter "+ident+"\n\nm\n"))
	f.Add(uint8(Tag), []byte("object "+fmt.Sprintf("%040d", 1)+"\ntype commit\ntag v1\ntagger "+ident+"\n\nm\n"))
	f.Add(uint8(Tree), append([]byte("100644 a\x00"), make([]byte, 20)...))
	f.Fuzz(func(t *testing.T, ty uint8, data []byte) {
		links, err := ParseObject(Type(ty), data)
		if err != nil && links != nil {
			t.Fatal("links returned with an error")
		}
		if len(links) > len(data) {
			t.Fatal("more links than bytes")
		}
	})
}

func indexSeeds() [][]byte {
	base := []byte("a base the fuzzer may name")
	a := []byte("alpha")
	tree := append([]byte("100644 a\x00"), make([]byte, 20)...)
	ident := "A U Thor <a@b.c> 1700000000 +0100"
	commit := []byte("tree " + fmt.Sprintf("%040d", 0) + "\nauthor " + ident + "\ncommitter " + ident + "\n\nm\n")
	seeds := [][]byte{
		buildPack(),
		buildPack(pobj{typ: 3, data: a}),
		buildPack(pobj{typ: 3, data: a}, pobj{typ: typeRefDelta, ref: blobID(a), data: insertDelta(5, []byte("zzzzz"))}),
		buildPack(pobj{typ: 3, data: a}, pobj{typ: typeOfsDelta, base: 0, data: append(append(varint(5), varint(5)...), copyOp(0, 5)...)}),
		buildPack(pobj{typ: typeRefDelta, ref: blobID(base), data: insertDelta(len(base), []byte("thin"))}),
		buildPack(pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit}),
	}
	return seeds
}

// TestWriteFuzzCorpus writes the seeds as committed corpus files
// (GITPROTO_WRITE_CORPUS=1), in the Go fuzz v1 format, named by content.
func TestWriteFuzzCorpus(t *testing.T) {
	if os.Getenv("GITPROTO_WRITE_CORPUS") != "1" {
		t.Skip("set GITPROTO_WRITE_CORPUS=1 to regenerate testdata/fuzz")
	}
	put := func(target string, args ...any) {
		var b bytes.Buffer
		b.WriteString("go test fuzz v1\n")
		for _, a := range args {
			switch v := a.(type) {
			case []byte:
				fmt.Fprintf(&b, "[]byte(%q)\n", v)
			case uint8:
				fmt.Fprintf(&b, "byte(%d)\n", v)
			}
		}
		sum := sha256.Sum256(b.Bytes())
		dir := filepath.Join("testdata", "fuzz", target)
		writeFile(t, filepath.Join(dir, fmt.Sprintf("%x", sum[:8])), b.Bytes())
	}
	for _, s := range indexSeeds() {
		put("FuzzIndex", s)
		put("FuzzIndexBody", uint8(2), s[12:len(s)-20])
		// truncations and a flipped byte of each seed: boundary shapes
		put("FuzzIndex", s[:len(s)/2])
		flipped := append([]byte(nil), s...)
		flipped[len(flipped)/2] ^= 0x40
		put("FuzzIndex", flipped)
	}
	for _, s := range structuredSeeds() {
		put("FuzzIndexStructured", s)
	}
	base := []byte("hello world")
	put("FuzzApplyDelta", base, insertDelta(11, []byte("abc")))
	put("FuzzApplyDelta", base, append(append(varint(11), varint(5)...), copyOp(6, 5)...))
	put("FuzzApplyDelta", base, append(append(varint(11), varint(1<<20)...), copyOp(0, 5)...))
	put("FuzzApplyDelta", base, []byte{0x0b, 0x01, 0x00})
	put("FuzzParseObject", uint8(Tree), append([]byte("40000 a\x00"), make([]byte, 20)...))
	put("FuzzParseObject", uint8(Tree), append([]byte("40000 .git\x00"), make([]byte, 20)...))
	put("FuzzParseObject", uint8(Commit), []byte("tree zz\n"))
	put("FuzzParseObject", uint8(Tag), []byte("object "+fmt.Sprintf("%040d", 1)+"\ntype blob\ntag t\n\nm"))
}
