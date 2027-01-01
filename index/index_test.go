// SPDX-License-Identifier: BSD-3-Clause

package index

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // the index's own trailer
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// build writes an index of the given version; v4 uses prefix compression.
func build(ver int, es []Entry, ext ...[]byte) []byte {
	var b bytes.Buffer
	b.WriteString("DIRC")
	binary.Write(&b, binary.BigEndian, uint32(ver))
	binary.Write(&b, binary.BigEndian, uint32(len(es)))
	prev := ""
	for _, e := range es {
		start := b.Len()
		b.Write(make([]byte, 24))
		binary.Write(&b, binary.BigEndian, e.Mode)
		b.Write(make([]byte, 12))
		b.Write(e.ID[:])
		flags := uint16(e.Stage) << 12
		if e.AssumeValid {
			flags |= flagAssumeValid
		}
		extended := e.SkipWorktree || e.IntentToAdd
		if extended {
			flags |= flagExtended
		}
		n := len(e.Path)
		if ver != 4 {
			flags |= uint16(min(n, flagNameMask))
		}
		binary.Write(&b, binary.BigEndian, flags)
		if extended {
			var x uint16
			if e.SkipWorktree {
				x |= extSkipWorktree
			}
			if e.IntentToAdd {
				x |= extIntentToAdd
			}
			binary.Write(&b, binary.BigEndian, x)
		}
		if ver == 4 {
			common := 0
			for common < len(prev) && common < n && prev[common] == e.Path[common] {
				common++
			}
			b.Write(encVarint(uint64(len(prev) - common)))
			b.WriteString(e.Path[common:])
			b.WriteByte(0)
			prev = e.Path
			continue
		}
		b.WriteString(e.Path)
		b.WriteByte(0)
		for (b.Len()-start)%8 != 0 {
			b.WriteByte(0)
		}
	}
	for _, x := range ext {
		b.Write(x)
	}
	sum := sha1.Sum(b.Bytes()) //nolint:gosec // see above
	b.Write(sum[:])
	return b.Bytes()
}

func encVarint(v uint64) []byte {
	out := []byte{byte(v & 0x7f)}
	for v >>= 7; v != 0; v >>= 7 {
		v--
		out = append([]byte{0x80 | byte(v&0x7f)}, out...)
	}
	return out
}

func extension(sig string, data []byte) []byte {
	b := []byte(sig)
	b = binary.BigEndian.AppendUint32(b, uint32(len(data)))
	return append(b, data...)
}

func resum(b []byte) []byte {
	s := sha1.Sum(b[:len(b)-20]) //nolint:gosec // see above
	copy(b[len(b)-20:], s[:])
	return b
}

func sample() []Entry {
	e := func(p string, mode uint32, stage uint8) Entry {
		var id [20]byte
		copy(id[:], p)
		return Entry{Path: p, Mode: mode, ID: id, Stage: stage}
	}
	return []Entry{e("a", 0o100644, 0), e("a/b", 0o100755, 0), e("a/c", 0o120000, 0), e("long/"+strings.Repeat("x", 300), 0o100644, 0), e("z", 0o160000, 0)}
}

func TestParseVersions(t *testing.T) {
	want := sample()
	for _, ver := range []int{2, 3, 4} {
		got, err := Parse(build(ver, want), Limits{})
		if err != nil {
			t.Fatalf("v%d: %v", ver, err)
		}
		if len(got) != len(want) {
			t.Fatalf("v%d: %d entries, want %d", ver, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("v%d entry %d: %+v, want %+v", ver, i, got[i], want[i])
			}
		}
	}
}

func TestParseFlags(t *testing.T) {
	es := sample()
	es[0].AssumeValid = true
	es[1].SkipWorktree = true
	es[2].IntentToAdd = true
	got, err := Parse(build(3, es), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].AssumeValid || got[0].SkipWorktree || !got[1].SkipWorktree || got[1].AssumeValid || !got[2].IntentToAdd || got[3].IntentToAdd {
		t.Fatalf("flags lost: %+v", got[:3])
	}
}

func TestParseLongName(t *testing.T) {
	long := strings.Repeat("d/", 3000) + "f" // beyond the 12-bit name length
	_, err := Parse(build(2, []Entry{{Path: long, Mode: 0o100644}}), Limits{MaxPath: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Parse(build(2, []Entry{{Path: long, Mode: 0o100644}}), Limits{}); err == nil {
		t.Fatal("a path over MaxPath was accepted")
	}
}

func TestParseStages(t *testing.T) {
	es := []Entry{{Path: "f", Mode: 0o100644, Stage: 1}, {Path: "f", Mode: 0o100644, Stage: 2}, {Path: "f", Mode: 0o100644, Stage: 3}}
	got, err := Parse(build(2, es), Limits{})
	if err != nil || got[0].Stage != 1 || got[2].Stage != 3 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestParseSkipHash(t *testing.T) {
	b := build(2, sample())
	zero := append([]byte{}, b...)
	clear(zero[len(zero)-20:])
	if _, err := Parse(zero, Limits{}); err != nil {
		t.Fatalf("an all-zero trailer (index.skipHash): %v", err)
	}
	bad := append([]byte{}, b...)
	bad[len(bad)-1] ^= 1
	if _, err := Parse(bad, Limits{}); err == nil {
		t.Fatal("a wrong non-zero trailer was accepted")
	}
	one := append([]byte{}, b...)
	clear(one[len(one)-20:])
	one[len(one)-1] = 1
	if _, err := Parse(one, Limits{}); err == nil {
		t.Fatal("a nearly-zero trailer was accepted")
	}
}

func TestParseRefusals(t *testing.T) {
	ok := sample()
	type tc struct {
		name string
		b    []byte
	}
	mut := func(f func([]byte)) []byte {
		b := build(2, ok)
		f(b)
		return resum(b)
	}
	cases := []tc{
		{"short", []byte("DIRC")},
		{"signature", mut(func(b []byte) { b[0] = 'X' })},
		{"version 1", mut(func(b []byte) { b[7] = 1 })},
		{"version 5", mut(func(b []byte) { b[7] = 5 })},
		{"count past file", mut(func(b []byte) { b[11] = 200 })},
		{"count over limit", mut(func(b []byte) { b[8] = 0xff })},
		{"padding not NUL", mut(func(b []byte) { b[12+62+1+0] = 'q' })},
		{"extended flag in v2", nil},
		{"split index", build(2, ok, extension("link", make([]byte, 4)))},
		{"unknown required extension", build(2, ok, extension("zzzz", nil))},
		{"extension overrun", build(2, ok, append(extension("TREE", nil)[:4], 0, 0, 1, 0))},
		{"truncated extension", build(2, ok, []byte("TRE"))},
		{"unordered", build(2, []Entry{{Path: "b", Mode: 0o100644}, {Path: "a", Mode: 0o100644}})},
		{"repeated", build(2, []Entry{{Path: "a", Mode: 0o100644}, {Path: "a", Mode: 0o100644}})},
		{"empty path", build(2, []Entry{{Path: "", Mode: 0o100644}})},
		{"trailer", func() []byte { b := build(2, ok); b[20] ^= 1; return b }()},
	}
	cases[7].b = build(2, []Entry{{Path: "a", Mode: 0o100644, SkipWorktree: true}}) // flagExtended in a v2 file
	for _, c := range cases {
		if _, err := Parse(c.b, Limits{MaxEntries: 100}); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	// Optional extensions and sdir-free files parse.
	if _, err := Parse(build(2, ok, extension("TREE", []byte("x")), extension("UNTR", nil)), Limits{}); err != nil {
		t.Errorf("optional extensions: %v", err)
	}
}

// A split index is refused by name, not as one more unknown extension: the
// message is what tells the user to turn core.splitIndex off.
func TestParseRefusesASplitIndexByName(t *testing.T) {
	_, err := Parse(build(2, sample(), extension("link", make([]byte, 4))), Limits{MaxEntries: 100})
	if err == nil || !strings.Contains(err.Error(), "split index") {
		t.Fatalf("error %v does not say it is a split index", err)
	}
}

func TestParseV4Bad(t *testing.T) {
	good := build(4, sample())
	for _, name := range []string{"strip past previous", "unterminated"} {
		b := append([]byte{}, good...)
		switch name {
		case "strip past previous":
			// the second entry's strip varint (offset 12+62+2 for the first path "a\0")
			b[12+62+2+62] = 0x7f
		case "unterminated":
			b = b[:12+62+1]
			b = resum(append(b, make([]byte, 20)...))
		}
		if _, err := Parse(b, Limits{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVarint(t *testing.T) {
	for _, v := range []uint64{0, 1, 127, 128, 129, 16511, 16512, 1 << 20, 1<<40 + 5} {
		got, n, err := varint(encVarint(v))
		if err != nil || got != v || n != len(encVarint(v)) {
			t.Errorf("%d: got %d (%d bytes) %v", v, got, n, err)
		}
	}
	for _, b := range [][]byte{nil, {0x80}, bytes.Repeat([]byte{0xff}, 12)} {
		if _, _, err := varint(b); err == nil {
			t.Errorf("%x: accepted", b)
		}
	}
}

// TestZeroLimitsAreDefault pins that a zero Limits is DefaultLimits, not "no bound".
func TestZeroLimitsAreDefault(t *testing.T) {
	huge := binary.BigEndian.AppendUint32(append([]byte("DIRC"), 0, 0, 0, 2), uint32(DefaultLimits.MaxEntries)+1)
	huge = append(huge, make([]byte, 20)...)
	if _, err := Parse(huge, Limits{}); err == nil || !strings.Contains(err.Error(), "entries") {
		t.Fatalf("%v", err)
	}
	if _, err := Parse(huge, Limits{MaxEntries: -1}); err == nil {
		t.Fatal("negative limit disabled the bound")
	}
}

func FuzzParse(f *testing.F) {
	for _, ver := range []int{2, 3, 4} {
		f.Add(build(ver, sample()))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		lim := Limits{MaxEntries: 1 << 12, MaxPath: 1 << 12, MaxBytes: 1 << 20}
		es, err := Parse(b, lim)
		if err != nil {
			return
		}
		// the amplification invariant: whatever the encoding, a parse that
		// succeeded holds no more than it was allowed to
		if h := held(es); h > lim.MaxBytes {
			t.Fatalf("a parse holding %d bytes passed a bound of %d", h, lim.MaxBytes)
		}
		if _, err := Parse(b, Limits{MaxEntries: 1 << 12, MaxPath: 1 << 12, MaxBytes: held(es) - 1}); err == nil && len(es) > 0 {
			t.Fatalf("a bound one byte under what %d entries hold still passed", len(es))
		}
		for i, e := range es {
			if e.Path == "" || strings.IndexByte(e.Path, 0) >= 0 {
				t.Fatalf("entry %d: bad path %q", i, e.Path)
			}
			if i > 0 && (e.Path < es[i-1].Path || e.Path == es[i-1].Path && e.Stage <= es[i-1].Stage) {
				t.Fatalf("entry %d out of order", i)
			}
		}
	})
}

// TestWriteSeeds regenerates the committed corpus: GITPROTO_WRITE_SEEDS=1 go test ./index -run WriteSeeds.
func TestWriteSeeds(t *testing.T) {
	if os.Getenv("GITPROTO_WRITE_SEEDS") != "1" {
		t.Skip("set GITPROTO_WRITE_SEEDS=1 to rewrite testdata/fuzz/FuzzParse")
	}
	dir := filepath.Join("testdata", "fuzz", "FuzzParse")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	flagged := sample()
	flagged[0].SkipWorktree = true
	flagged[1].IntentToAdd = true
	seeds := map[string][]byte{
		"seed-v2":           build(2, sample()),
		"seed-v3-flags":     build(3, flagged),
		"seed-v4":           build(4, sample()),
		"seed-skiphash":     func() []byte { b := build(2, sample()); clear(b[len(b)-20:]); return b }(),
		"seed-link":         build(2, sample(), extension("link", make([]byte, 4))),
		"seed-optional-ext": build(2, sample(), extension("TREE", []byte("0 0\n")), extension("UNTR", nil)),
		"seed-unordered":    build(2, []Entry{{Path: "b", Mode: 0o100644}, {Path: "a", Mode: 0o100644}}),
	}
	for name, b := range seeds {
		body := fmt.Sprintf("go test fuzz v1\n[]byte(%q)\n", b)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
