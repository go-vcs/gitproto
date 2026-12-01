package objects

import (
	"errors"
	"strings"
	"testing"
)

// Regression tests of the second review of #24: NUL and control bytes in a
// commit, a duplicate signature header, the header of a hash, the memory of a
// tree at its bound.

func commitWith(author, committer, headers, msg string) string {
	return "tree " + fzID + "\nauthor " + author + "\ncommitter " + committer + "\n" + headers + "\n" + msg
}

func TestNULAndControlBytesInACommit(t *testing.T) {
	const who = "A <a> 7 +0000"
	for name, in := range map[string]string{
		"NUL in author name":   commitWith("A\x00B <a> 7 +0000", who, "", "m\n"),
		"NUL in author email":  commitWith("A <a\x00b> 7 +0000", who, "", "m\n"),
		"NUL in committer":     commitWith(who, "A\x00 <a> 7 +0000", "", "m\n"),
		"NUL in header key":    commitWith(who, who, "k\x00 v\n", "m\n"),
		"NUL in header value":  commitWith(who, who, "encoding utf\x008\n", "m\n"),
		"NUL in continuation":  commitWith(who, who, "gpgsig a\n b\x00c\n", "m\n"),
		"NUL, empty value":     commitWith(who, who, "k \x00\n", "m\n"),
		"CR in name":           commitWith("A\rB <a> 7 +0000", who, "", "m\n"),
		"ESC in name":          commitWith("A\x1b[2K <a> 7 +0000", who, "", "m\n"),
		"tab in name":          commitWith("A\tB <a> 7 +0000", who, "", "m\n"),
		"DEL in name":          commitWith("A\x7fB <a> 7 +0000", who, "", "m\n"),
		"CR in email":          commitWith("A <a\rb> 7 +0000", who, "", "m\n"),
		"control in committer": commitWith(who, "A\x01 <a> 7 +0000", "", "m\n"),
	} {
		if c, err := DecodeCommit([]byte(in)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: accepted %+v, err %v", name, c, err)
		}
	}
	// A NUL in the message is not a header: git's fsck reads the message as bytes.
	if _, err := DecodeCommit([]byte(commitWith(who, who, "", "m\x00n\n"))); err != nil {
		t.Errorf("NUL in the message: %v", err)
	}
	// A tag's tagger has the same rule.
	tg := "object " + fzID + "\ntype commit\ntag v\ntagger A\x1b <a> 7 +0000\n\n"
	if _, err := DecodeTag([]byte(tg)); !errors.Is(err, ErrCorrupt) {
		t.Errorf("ESC in a tagger: %v", err)
	}
}

func TestEncodeRefusesNULAndControlBytes(t *testing.T) {
	ok := Signature{Name: "A", Email: "a", When: 7, TZ: "+0000"}
	with := func(f func(*Signature)) Signature { s := ok; f(&s); return s }
	for name, c := range map[string]*CommitObject{
		"NUL in name":    {Author: with(func(s *Signature) { s.Name = "A\x00B" }), Committer: ok},
		"NUL in email":   {Author: ok, Committer: with(func(s *Signature) { s.Email = "a\x00" })},
		"CR in name":     {Author: with(func(s *Signature) { s.Name = "A\rB" }), Committer: ok},
		"ESC in name":    {Author: ok, Committer: with(func(s *Signature) { s.Name = "\x1b" })},
		"DEL in email":   {Author: with(func(s *Signature) { s.Email = "\x7f" }), Committer: ok},
		"NUL in key":     {Author: ok, Committer: ok, Headers: []Header{{Key: "k\x00", Value: "v"}}},
		"NUL in value":   {Author: ok, Committer: ok, Headers: []Header{{Key: "k", Value: "v\x00"}}},
		"NUL in a later": {Author: ok, Committer: ok, Headers: []Header{{Key: "a", Value: "b"}, {Key: "k", Value: "x\ny\x00"}}},
	} {
		if b, err := c.Encode(); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: Encode = %q, %v", name, b, err)
		}
	}
	tg := &TagObject{TargetType: Commit, Name: "v", Tagger: &Signature{Name: "A\x00", Email: "a", When: 7, TZ: "+0000"}}
	if b, err := tg.Encode(); !errors.Is(err, ErrCorrupt) {
		t.Errorf("tagger with NUL: Encode = %q, %v", b, err)
	}
}

func TestDuplicateSignatureHeader(t *testing.T) {
	const who = "A <a> 7 +0000"
	for name, h := range map[string]string{
		"gpgsig twice":          "gpgsig a\ngpgsig b\n",
		"gpgsig, other, gpgsig": "gpgsig a\n b\nencoding x\ngpgsig c\n",
		"sha256 twice":          "gpgsig-sha256 a\ngpgsig-sha256 b\n",
	} {
		if c, err := DecodeCommit([]byte(commitWith(who, who, h, "m\n"))); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: accepted %+v, err %v", name, c.Headers, err)
		}
	}
	// One of each is fine, and so are repeated headers of any other name.
	for name, h := range map[string]string{
		"one of each":         "gpgsig a\ngpgsig-sha256 b\n",
		"mergetag twice":      "mergetag a\nmergetag b\n",
		"gpgsig prefix twice": "gpgsig-x a\ngpgsig-x b\n",
	} {
		in := commitWith(who, who, h, "m\n")
		c, err := DecodeCommit([]byte(in))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if b, err := c.Encode(); err != nil || string(b) != in {
			t.Errorf("%s: Encode = %q, %v", name, b, err)
		}
	}
	ok := Signature{Name: "A", Email: "a", When: 7, TZ: "+0000"}
	for _, key := range []string{"gpgsig", "gpgsig-sha256"} {
		c := &CommitObject{Author: ok, Committer: ok, Headers: []Header{{Key: key, Value: "a"}, {Key: key, Value: "b"}}}
		if b, err := c.Encode(); !errors.Is(err, ErrCorrupt) {
			t.Errorf("Encode two %s: %q, %v", key, b, err)
		}
	}
}

func TestObjectHeaderRefusals(t *testing.T) {
	if _, err := ObjectHeader(Type(9), 0); !errors.Is(err, ErrType) {
		t.Errorf("unknown type: %v", err)
	}
	if _, err := ObjectHeader(Type(0), 0); !errors.Is(err, ErrType) {
		t.Errorf("type 0: %v", err)
	}
	if _, err := ObjectHeader(Blob, -1); !errors.Is(err, ErrSize) {
		t.Errorf("negative size: %v", err)
	}
	if _, err := NewHasher(SHA1, Blob, -1); !errors.Is(err, ErrSize) {
		t.Errorf("NewHasher, negative size: %v", err)
	}
	for _, c := range []struct {
		t    Type
		size int64
		want string
	}{{Commit, 0, "commit 0\x00"}, {Tree, 7, "tree 7\x00"}, {Blob, 1 << 40, "blob 1099511627776\x00"}, {Tag, 3, "tag 3\x00"}} {
		if h, err := ObjectHeader(c.t, c.size); err != nil || string(h) != c.want {
			t.Errorf("ObjectHeader(%v, %d) = %q, %v", c.t, c.size, h, err)
		}
	}
}

// The tree at the entry bound, at the real bounds, costs a small multiple of its
// input and its entries are allocated once; one entry more is refused. CI runs
// every Bomb test under GOMEMLIMIT.
func TestBombTreeAtBound(t *testing.T) {
	ent := "40000 a\x00" + strings.Repeat("\x01", 20)
	in := []byte(strings.Repeat(ent, MaxTreeEntries))
	var tr *TreeObject
	n := heapGrowth(func() {
		var err error
		if tr, err = DecodeTree(in); err != nil {
			t.Fatal(err)
		}
	})
	if len(tr.Entries) != MaxTreeEntries || cap(tr.Entries) != MaxTreeEntries {
		t.Errorf("entries: len %d cap %d", len(tr.Entries), cap(tr.Entries))
	}
	if limit := uint64(len(in)) * 7 / 2; n > limit {
		t.Errorf("a %d byte tree of %d entries cost %d bytes (limit %d)", len(in), MaxTreeEntries, n, limit)
	}
	in = append(in, ent...)
	if _, err := DecodeTree(in); !errors.Is(err, ErrLimit) {
		t.Errorf("one entry over the bound: %v", err)
	}
}

func TestTreeNamesSurviveTheInput(t *testing.T) {
	in := []byte("100644 abc\x00" + strings.Repeat("\x01", 20) + "40000 de\x00" + strings.Repeat("\x02", 20))
	tr, err := DecodeTree(in)
	if err != nil {
		t.Fatal(err)
	}
	for i := range in {
		in[i] = 'x'
	}
	if tr.Entries[0].Name != "abc" || tr.Entries[1].Name != "de" {
		t.Errorf("names changed with the input: %q %q", tr.Entries[0].Name, tr.Entries[1].Name)
	}
}
