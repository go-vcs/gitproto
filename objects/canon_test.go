package objects

// Tests promoted from the adversarial review of go-vcs/gitproto#24: Encode
// refuses what Decode refuses, and no two byte strings decode to the same value.

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pjbgf/sha1cd"
)

const rvID = "0123456789abcdef0123456789abcdef01234567"

func TestTagTypePrefixRequired(t *testing.T) {
	for _, typ := range []string{"commit", "tree", "blob", "tag"} {
		forged := "object " + rvID + "\n" + typ + "\ntag v1\n\nmsg\n"
		if tg, err := DecodeTag([]byte(forged)); err == nil {
			t.Errorf("a tag whose type line is the bare word %q was accepted as %+v", typ, tg)
		}
	}
}

func TestEncodeRefusals(t *testing.T) {
	var id ID
	who := Signature{Name: "A", Email: "a@x", When: 1, TZ: "+0000"}
	with := func(f func(*Signature)) Signature { s := who; f(&s); return s }
	commit := func(a, c Signature, hs ...Header) *CommitObject {
		return &CommitObject{Tree: id, Author: a, Committer: c, Headers: hs, Message: "m\n"}
	}
	for name, c := range map[string]*CommitObject{
		"LF in author name":     commit(with(func(s *Signature) { s.Name = "M <m@x> 1 +0000\ncommitter V <v@x> 1 +0000\n\nforged" }), who),
		"LT in name":            commit(with(func(s *Signature) { s.Name = "a<b" }), who),
		"GT in name":            commit(with(func(s *Signature) { s.Name = "a>b" }), who),
		"LF in email":           commit(who, with(func(s *Signature) { s.Email = "a\nb" })),
		"LT in email":           commit(who, with(func(s *Signature) { s.Email = "a<b" })),
		"GT in email":           commit(who, with(func(s *Signature) { s.Email = "a>b" })),
		"negative time":         commit(with(func(s *Signature) { s.When = -1 }), who),
		"empty zone":            commit(who, with(func(s *Signature) { s.TZ = "" })),
		"short zone":            commit(who, with(func(s *Signature) { s.TZ = "+000" })),
		"zone sign":             commit(who, with(func(s *Signature) { s.TZ = "*0000" })),
		"zone digit":            commit(who, with(func(s *Signature) { s.TZ = "+00x0" })),
		"header key with LF":    commit(who, who, Header{Key: "k\n\ninjected", Value: "v"}),
		"header key with space": commit(who, who, Header{Key: "k v", Value: "v"}),
		"empty header key":      commit(who, who, Header{Key: "", Value: "v"}),
	} {
		if _, err := c.Encode(); !errors.Is(err, ErrCorrupt) {
			t.Errorf("commit, %s: err = %v", name, err)
		}
	}

	tag := func(f func(*TagObject)) *TagObject {
		tg := &TagObject{Target: id, TargetType: Commit, Name: "v1", Tagger: &who, Message: "m\n"}
		f(tg)
		return tg
	}
	const sig = "-----BEGIN PGP SIGNATURE-----\nx\n"
	for name, tg := range map[string]*TagObject{
		"LF in name":        tag(func(t *TagObject) { t.Name = "v1\ntagger V <v@x> 1 +0000" }),
		"empty name":        tag(func(t *TagObject) { t.Name = "" }),
		"DEL in name":       tag(func(t *TagObject) { t.Name = "a\x7f" }),
		"type 0":            tag(func(t *TagObject) { t.TargetType = 0 }),
		"type 9":            tag(func(t *TagObject) { t.TargetType = Type(9) }),
		"bad tagger":        tag(func(t *TagObject) { s := who; s.Name = "a\nb"; t.Tagger = &s }),
		"sig not at marker": tag(func(t *TagObject) { t.Signature = "plain\n" }),
		"sig mid-line":      tag(func(t *TagObject) { t.Message = "m"; t.Signature = sig }),
		"marker in message": tag(func(t *TagObject) { t.Message = sig + "m\n" }),
	} {
		if _, err := tg.Encode(); !errors.Is(err, ErrCorrupt) {
			t.Errorf("tag, %s: err = %v", name, err)
		}
	}

	ent := func(m Mode, name string) *TreeObject {
		return &TreeObject{Entries: []Entry{{Mode: m, Name: name}}}
	}
	inj := "a\x00" + strings.Repeat("\x11", 20) + "100755 hooks"
	for name, tr := range map[string]*TreeObject{
		"NUL in name": ent(ModeRegular, inj),
		"..":          ent(ModeRegular, ".."),
		".":           ent(ModeRegular, "."),
		"slash":       ent(ModeRegular, "a/b"),
		"empty name":  ent(ModeRegular, ""),
		"mode 0":      ent(0, "x"),
		"mode fifo":   ent(0o010644, "x"),
		"mode wide":   ent(0o10100644, "x"), // a valid type, eight digits
	} {
		if _, err := tr.Encode(); !errors.Is(err, ErrCorrupt) {
			t.Errorf("tree, %s: err = %v", name, err)
		}
	}
}

func TestEncodeLimits(t *testing.T) {
	defer func(a, b, c int) { maxObjectBytes, maxTreeEntries, maxHeaders = a, b, c }(maxObjectBytes, maxTreeEntries, maxHeaders)
	maxObjectBytes, maxTreeEntries, maxHeaders = 300, 2, 2
	var id ID
	who := Signature{Name: "A", Email: "a@x", When: 1, TZ: "+0000"}
	c := &CommitObject{Tree: id, Author: who, Committer: who}
	if _, err := c.Encode(); err != nil {
		t.Fatal(err)
	}
	c.Parents = []ID{id, id, id}
	if _, err := c.Encode(); !errors.Is(err, ErrLimit) {
		t.Errorf("parents: %v", err)
	}
	c.Parents = nil
	c.Headers = []Header{{"a", ""}, {"b", ""}, {"c", ""}}
	if _, err := c.Encode(); !errors.Is(err, ErrLimit) {
		t.Errorf("headers: %v", err)
	}
	c.Headers = nil
	c.Message = strings.Repeat("x", 300)
	if _, err := c.Encode(); !errors.Is(err, ErrLimit) {
		t.Errorf("commit size: %v", err)
	}
	tg := &TagObject{Target: id, TargetType: Blob, Name: "v", Message: strings.Repeat("x", 300)}
	if _, err := tg.Encode(); !errors.Is(err, ErrLimit) {
		t.Errorf("tag size: %v", err)
	}
	tr := &TreeObject{Entries: []Entry{{ModeRegular, "a", id}, {ModeRegular, "b", id}, {ModeRegular, "c", id}}}
	if _, err := tr.Encode(); !errors.Is(err, ErrLimit) {
		t.Errorf("tree entries: %v", err)
	}
	maxTreeEntries = 100
	tr = &TreeObject{}
	for i := 0; i < 10; i++ {
		tr.Entries = append(tr.Entries, Entry{ModeRegular, strings.Repeat("n", 9) + string(rune('a'+i)), id})
	}
	if _, err := tr.Encode(); !errors.Is(err, ErrLimit) {
		t.Errorf("tree size: %v", err)
	}
}

// Whatever Encode writes, Decode reads back as the same value.
func TestEncodeDecodeRoundTrip(t *testing.T) {
	var id ID
	id[0] = 7
	who := Signature{Name: "", Email: "", When: 0, TZ: "-0000"}
	c := &CommitObject{Tree: id, Parents: []ID{id, {}}, Author: who, Committer: Signature{"B C", "b@c", 1465981137, "-0130"},
		Headers: []Header{{"gpgsig", "-----BEGIN PGP SIGNATURE-----\n\nabc\n-----END PGP SIGNATURE-----"}, {"k", ""}, {"j", "a\n\nb\n"}}, Message: "m\n\nbody"}
	b := mustEncode(t, c)
	got, err := DecodeCommit(b)
	if err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("commit: %+v %v", got, err)
	}
	tagger := Signature{"T", "t@x", 5, "+0530"}
	for _, tg := range []*TagObject{
		{Target: id, TargetType: Tree, Name: "v 1", Tagger: &tagger, Message: "m\n", Signature: "-----BEGIN SSH SIGNATURE-----\nx\n"},
		{Target: id, TargetType: Tag, Name: "old", Message: ""},
		{Target: id, TargetType: Blob, Name: "w", Message: "m\n" + signatureMarkers[0] + "\nfirst\n", Signature: signatureMarkers[1] + "\n"},
	} {
		gt, err := DecodeTag(mustEncode(t, tg))
		if err != nil || !reflect.DeepEqual(gt, tg) {
			t.Fatalf("tag: %+v %v", gt, err)
		}
	}
	tr := &TreeObject{Entries: []Entry{{ModeDir, "d", id}, {ModeDeprecated, "x", id}, {ModeSymlink, "l", id}, {ModeSubmodule, "s", id}}}
	gr, err := DecodeTree(mustEncode(t, tr))
	if err != nil || !reflect.DeepEqual(gr, tr) {
		t.Fatalf("tree: %+v %v", gr, err)
	}
}

// Distinct byte strings never decode to the same value: the forms git reads
// but Encode would not write are refused.
func TestNoHashConfusion(t *testing.T) {
	head := "tree " + rvID + "\n"
	canon := head + "author A <a> 7 +0000\ncommitter C <c> 7 +0000\n\n"
	for name, other := range map[string]string{
		"no blank line":    head + "author A <a> 7 +0000\ncommitter C <c> 7 +0000\n",
		"no final LF":      head + "author A <a> 7 +0000\ncommitter C <c> 7 +0000",
		"zero-padded date": head + "author A <a> 007 +0000\ncommitter C <c> 7 +0000\n\n",
		"key, no space":    canon[:len(canon)-1] + "k\n\n",
		"empty name":       head + "author <a> 7 +0000\ncommitter C <c> 7 +0000\n\n",
	} {
		if _, err := DecodeCommit([]byte(canon)); err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeCommit([]byte(other)); !errors.Is(err, ErrNonCanonical) {
			t.Errorf("commit, %s: err = %v", name, err)
		}
	}
	// A double space before '<' is a name ending in a space, a different value.
	a, _ := DecodeCommit([]byte(head + "author A  <a> 7 +0000\ncommitter C <c> 7 +0000\n\n"))
	b, _ := DecodeCommit([]byte(canon))
	if a == nil || reflect.DeepEqual(a, b) || a.Author.Name != "A " {
		t.Errorf("double space: %+v", a)
	}
	for _, mode := range []string{"0100644", "040000"} {
		_, err := DecodeTree(append([]byte(mode+" f\x00"), make([]byte, 20)...))
		if !errors.Is(err, ErrNonCanonical) {
			t.Errorf("tree mode %s: %v", mode, err)
		}
	}
}

// git's parse_signed_buffer (gpg-interface.c) keeps the match of the LAST line
// that begins a signature: an earlier marker line stays in the message.
func TestTagSignatureSplitsAtLastMarker(t *testing.T) {
	body := "m\n" + signatureMarkers[0] + "\nfirst\n"
	sig := signatureMarkers[2] + "\nsecond\n"
	tg, err := DecodeTag([]byte("object " + rvID + "\ntype commit\ntag v\n\n" + body + sig))
	if err != nil || tg.Message != body || tg.Signature != sig {
		t.Fatalf("%+v %v", tg, err)
	}
	if m, s := splitSignature("plain\nno marker"); m != "plain\nno marker" || s != "" {
		t.Errorf("no marker: %q %q", m, s)
	}
}

func TestHashRefusesUnknownType(t *testing.T) {
	for _, ty := range []Type{0, Type(9)} {
		if _, err := ComputeHash(SHA1, ty, nil); !errors.Is(err, ErrType) {
			t.Errorf("type %d: %v", ty, err)
		}
		if _, err := NewHasher(SHA1, ty, 0); !errors.Is(err, ErrType) {
			t.Errorf("hasher, type %d: %v", ty, err)
		}
	}
}

// Not a refusal test, a witness: SHA-1DC detection is ON in this build. The
// SHAttered PDF ships in the module cache as the dependency's own test data;
// nothing colliding is committed here.
func TestSHA1DCIsOn(t *testing.T) {
	cache := os.Getenv("GOMODCACHE")
	if cache == "" {
		home, _ := os.UserHomeDir()
		cache = filepath.Join(home, "go", "pkg", "mod")
	}
	data, err := os.ReadFile(filepath.Join(cache, "github.com/pjbgf/sha1cd@v0.7.0/test/testdata/files/shattered-1.pdf"))
	if err != nil {
		t.Skip(err)
	}
	h := sha1cd.New()
	h.Write(data)
	if _, col := h.(sha1cd.CollisionResistantHash).CollisionResistantSum(nil); !col {
		t.Fatal("sha1cd did not flag shattered-1.pdf")
	}
}
