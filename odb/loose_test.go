package odb

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"hash"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func TestParseLooseHeader(t *testing.T) {
	ok := map[string]packfile.Type{"commit 5\x00": packfile.Commit, "tree 0\x00": packfile.Tree, "blob 12\x00": packfile.Blob, "tag 2147483647\x00": packfile.Tag}
	for h, want := range ok {
		ty, n, hl, err := parseLooseHeader([]byte(h + "xyz"))
		if err != nil || ty != want || hl != len(h) || n == 0 && !strings.Contains(h, " 0\x00") {
			t.Errorf("%q: %v %d %d %v", h, ty, n, hl, err)
		}
	}
	bad := map[string]error{
		"blob 5":               packfile.ErrCorrupt, // no NUL
		"blob5\x00":            packfile.ErrCorrupt, // no space
		"blorb 5\x00":          packfile.ErrCorrupt,
		"Blob 5\x00":           packfile.ErrCorrupt,
		"blob \x00":            packfile.ErrCorrupt,
		"blob 05\x00":          packfile.ErrCorrupt,
		"blob -5\x00":          packfile.ErrCorrupt,
		"blob +5\x00":          packfile.ErrCorrupt,
		"blob 5a\x00":          packfile.ErrCorrupt,
		"blob  5\x00":          packfile.ErrCorrupt,
		"blob 12345678901\x00": packfile.ErrCorrupt,
		"blob 2147483648\x00":  packfile.ErrLimit,
		"":                     packfile.ErrCorrupt,
	}
	for h, want := range bad {
		if _, _, _, err := parseLooseHeader([]byte(h)); !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", h, err, want)
		}
	}
}

func readOne(t *testing.T, s *Store, id packfile.ID, max int) (packfile.Type, []byte, error) {
	t.Helper()
	return s.Read(context.Background(), id, max)
}

func TestLooseRoundTripAndRefusals(t *testing.T) {
	dir := newObjects(t)
	body := []byte("hello loose world\n")
	id := oid(packfile.Blob, body)
	writeLoose(t, dir, id, looseRaw("blob", body))
	empty := oid(packfile.Blob, nil)
	writeLoose(t, dir, empty, looseRaw("blob", nil))
	s := mustOpen(t, dir, Limits{})
	ty, got, err := readOne(t, s, id, 100)
	if err != nil || ty != packfile.Blob || !bytes.Equal(got, body) {
		t.Fatalf("read: %v %v %q", ty, err, got)
	}
	if ty, ok, err := s.Type(context.Background(), id); ty != packfile.Blob || !ok || err != nil {
		t.Fatalf("Type: %v %v %v", ty, ok, err)
	}
	if _, d, err := readOne(t, s, empty, 0); err != nil || len(d) != 0 {
		t.Fatalf("empty: %v", err)
	}
	// exact bound passes, one less refuses
	if _, _, err := readOne(t, s, id, len(body)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readOne(t, s, id, len(body)-1); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("max-1: %v", err)
	}
	if _, _, err := readOne(t, s, id, -1); err == nil {
		t.Fatal("negative max")
	}
	// the budget of the call
	small := mustOpen(t, dir, Limits{MaxInflateBytes: 5})
	if _, _, err := readOne(t, small, id, 100); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("budget: %v", err)
	}

	bad := func(name string, id packfile.ID, raw []byte, want error) {
		t.Helper()
		d := newObjects(t)
		writeLoose(t, d, id, raw)
		st := mustOpen(t, d, Limits{})
		if _, _, err := readOne(t, st, id, 1<<20); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	other := oid(packfile.Blob, []byte("other"))
	bad("hash mismatch", other, looseRaw("blob", body), packfile.ErrCorrupt)
	bad("type lies", oid(packfile.Blob, body), looseRaw("tree", body), packfile.ErrCorrupt)
	long := append(looseRaw("blob", body), "extra"...)
	bad("longer than declared", id, long, packfile.ErrCorrupt)
	bad("longer than declared, in the header read", oid(packfile.Blob, []byte("a")), append(looseRaw("blob", []byte("a")), "bcdefghijklmnopqrstuvwxyz"...), packfile.ErrCorrupt)
	bad("shorter than declared", id, append([]byte("blob 99\x00"), body...), packfile.ErrCorrupt)
	bad("no NUL", id, []byte("blob 18 "+strings.Repeat("x", 40)), packfile.ErrCorrupt)
	bad("prefix past size", id, append([]byte("blob 1\x00"), body...), packfile.ErrCorrupt)
	bad("declares 2 GiB", id, []byte("blob 2147483647\x00x"), packfile.ErrLimit)

	// not a zlib stream, and a truncated one
	d := newObjects(t)
	h := id.String()
	os.MkdirAll(filepath.Join(d, h[:2]), 0o755)
	os.WriteFile(filepath.Join(d, h[:2], h[2:]), []byte("not zlib at all"), 0o644)
	if _, _, err := readOne(t, mustOpen(t, d, Limits{}), id, 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("not zlib: %v", err)
	}
	z := zbytes(looseRaw("blob", body))
	os.WriteFile(filepath.Join(d, h[:2], h[2:]), z[:len(z)-6], 0o644)
	if _, _, err := readOne(t, mustOpen(t, d, Limits{}), id, 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("truncated: %v", err)
	}
	z[len(z)-1] ^= 1 // adler32
	os.WriteFile(filepath.Join(d, h[:2], h[2:]), z, 0o644)
	if _, _, err := readOne(t, mustOpen(t, d, Limits{}), id, 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("bad adler: %v", err)
	}
	// an empty file: header read hits EOF at once
	os.WriteFile(filepath.Join(d, h[:2], h[2:]), nil, 0o644)
	if _, _, err := readOne(t, mustOpen(t, d, Limits{}), id, 100); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("empty file: %v", err)
	}
}

func TestLooseNotRegular(t *testing.T) {
	dir := newObjects(t)
	id := oid(packfile.Blob, []byte("x"))
	h := id.String()
	os.MkdirAll(filepath.Join(dir, h[:2]), 0o755)
	target := filepath.Join(t.TempDir(), "t")
	os.WriteFile(target, zbytes(looseRaw("blob", []byte("x"))), 0o644)
	if err := os.Symlink(target, filepath.Join(dir, h[:2], h[2:])); err != nil {
		t.Skip("no symlinks")
	}
	s := mustOpen(t, dir, Limits{})
	if _, _, err := readOne(t, s, id, 10); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("symlink: %v", err)
	}
	if _, _, err := s.Type(context.Background(), id); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("Type symlink: %v", err)
	}
}

type fakeCollision struct{ hash.Hash }

func (f fakeCollision) CollisionResistantSum(b []byte) ([]byte, bool) { return f.Sum(b), true }

func TestLooseCollisionRefused(t *testing.T) {
	old := newSHA1
	newSHA1 = func() hash.Hash { return fakeCollision{old()} }
	defer func() { newSHA1 = old }()
	dir := newObjects(t)
	id := oid2(packfile.Blob, []byte("x"), old)
	writeLoose(t, dir, id, looseRaw("blob", []byte("x")))
	s := mustOpen(t, dir, Limits{})
	if _, _, err := readOne(t, s, id, 10); !errors.Is(err, packfile.ErrCollision) {
		t.Fatalf("collision: %v", err)
	}
}

func oid2(ty packfile.Type, d []byte, mk func() hash.Hash) packfile.ID {
	h := mk()
	h.Write([]byte(ty.String() + " " + itoa(len(d)) + "\x00"))
	h.Write(d)
	var id packfile.ID
	copy(id[:], h.Sum(nil))
	return id
}

// A loose object whose stream inflates to far more than its header declares is
// cut at the declared size, under a memory limit.
func TestLooseZlibBomb(t *testing.T) {
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	dir := newObjects(t)
	id := oid(packfile.Blob, []byte("bomb"))
	h := id.String()
	os.MkdirAll(filepath.Join(dir, h[:2]), 0o755)
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	w.Write([]byte("blob 1000\x00"))
	zeros := make([]byte, 1<<20)
	for i := 0; i < 64; i++ { // 64 MiB of zeros, tens of KiB compressed
		w.Write(zeros)
	}
	w.Close()
	os.WriteFile(filepath.Join(dir, h[:2], h[2:]), buf.Bytes(), 0o644)
	s := mustOpen(t, dir, Limits{})
	if _, _, err := readOne(t, s, id, 1<<30); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("bomb: %v", err)
	}
	// and one that declares more than the call allows
	raw := looseRaw("blob", make([]byte, 5<<20))
	id2 := oid(packfile.Blob, make([]byte, 5<<20))
	writeLoose(t, dir, id2, raw)
	if _, _, err := readOne(t, s, id2, 1<<20); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("declared above max: %v", err)
	}
}

func TestAbsentLooseDirNotADir(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	id := oid(packfile.Blob, []byte("nothing"))
	if _, ok, err := s.Type(context.Background(), id); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	if _, _, err := readOne(t, s, id, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}
