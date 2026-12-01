package objects

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

const fzID = "0123456789abcdef0123456789abcdef01234567"

func seedCommits(f *testing.F) {
	for _, s := range []string{
		"",
		"tree " + fzID + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 -0130\n\nmsg\n",
		"tree " + fzID + "\nparent " + fzID + "\nparent " + fzID + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0530\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n abc\n -----END PGP SIGNATURE-----\nencoding latin1\n\nsigned\n",
		"tree " + fzID + "\nauthor <a> 1 +0000\ncommitter  <c> 2 +0100\nk\n",
		"tree " + fzID + "\nauthor  <a> 1 +0000\ncommitter  <c> 2 +0100\nk \n\n",
	} {
		f.Add([]byte(s))
	}
}

// The property of all three decoders (see ErrNonCanonical): an input either is
// refused or encodes back to the very bytes it came from.
func FuzzDecodeCommit(f *testing.F) {
	seedCommits(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		c, err := DecodeCommit(data)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrLimit) {
				t.Fatalf("error outside the contract: %v", err)
			}
			return
		}
		if enc, err := c.Encode(); err != nil || !bytes.Equal(enc, data) {
			t.Fatalf("Encode(Decode(b)) != b: %v\n%q\n%q", err, enc, data)
		}
		_ = c.Author.OffsetSeconds()
	})
}

func FuzzDecodeTag(f *testing.F) {
	for _, s := range []string{
		"",
		"object " + fzID + "\ntype commit\ntag v1\ntagger T <t> 1 +0000\n\nmsg\n-----BEGIN PGP SIGNATURE-----\nx\n-----END PGP SIGNATURE-----\n",
		"object " + fzID + "\ntype tree\ntag old\n\nno tagger",
		"object " + fzID + "\ntype tree\ntag old\n\n-----BEGIN PGP SIGNATURE-----\na\n-----BEGIN SSH SIGNATURE-----\nb\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		tg, err := DecodeTag(data)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrLimit) {
				t.Fatalf("error outside the contract: %v", err)
			}
			return
		}
		if enc, err := tg.Encode(); err != nil || !bytes.Equal(enc, data) {
			t.Fatalf("Encode(Decode(b)) != b: %v\n%q\n%q", err, enc, data)
		}
	})
}

func FuzzDecodeTree(f *testing.F) {
	ent := func(mode, name string) string { return mode + " " + name + "\x00" + strings.Repeat("\x07", 20) }
	for _, s := range []string{
		"",
		ent("100644", "a") + ent("40000", "b"),
		ent("040000", "d") + ent("100664", "x") + ent("160000", "sub") + ent("120000", "l"),
		ent("100644", "a/b"),
		ent("100644", ".."),
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		tr, err := DecodeTree(data)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrLimit) {
				t.Fatalf("error outside the contract: %v", err)
			}
			return
		}
		if enc, err := tr.Encode(); err != nil || !bytes.Equal(enc, data) {
			t.Fatalf("Encode(Decode(b)) != b: %v\n%q\n%q", err, enc, data)
		}
		for _, e := range tr.Entries {
			if e.Name == "" || strings.ContainsAny(e.Name, "/") || e.Name == "." || e.Name == ".." {
				t.Fatalf("forbidden name %q accepted", e.Name)
			}
		}
	})
}

func FuzzComputeHash(f *testing.F) {
	f.Add([]byte("hello\n"), byte(3))
	f.Fuzz(func(t *testing.T, data []byte, ty byte) {
		a, err1 := ComputeHash(SHA1, Type(ty%4+1), data)
		h, _ := NewHasher(SHA1, Type(ty%4+1), int64(len(data)))
		h.Write(data[:len(data)/2])
		h.Write(data[len(data)/2:])
		b, err2 := h.Sum()
		if a != b || (err1 == nil) != (err2 == nil) {
			t.Fatal("one-shot and streamed hashes differ")
		}
	})
}
