package odb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// Tests of the first review round of go-vcs/gitproto#26 (one correctness and
// one security review). Each pins a fix.

// copyThenInsert is a delta that copies the whole base and appends tail.
func copyThenInsert(baseLen int, tail []byte) []byte {
	d := append(varint(uint64(baseLen)), varint(uint64(baseLen+len(tail)))...)
	d = append(d, 0x80|0x10|0x20|0x40, byte(baseLen), byte(baseLen>>8), byte(baseLen>>16))
	return append(d, append([]byte{byte(len(tail))}, tail...)...)
}

// bigChain is a base of size bytes and k deltas, each copying the previous
// result and appending one byte. The payloads are tiny, the results are not.
func bigChain(size, k int) (*pb, packfile.ID) {
	p := newPB()
	cur := bytes.Repeat([]byte{'x'}, size)
	off := p.base(packfile.Blob, cur)
	var last packfile.ID
	for i := 0; i < k; i++ {
		d := copyThenInsert(len(cur), []byte{byte('a' + i%26)})
		next := append(append([]byte(nil), cur...), byte('a'+i%26))
		doff := int64(p.buf.Len())
		last = oid(packfile.Blob, next)
		p.add(last, encHeader(6, uint64(len(d))), encOfs(uint64(doff-off)), zbytes(d))
		off, cur = doff, next
	}
	return p, last
}

func TestDefaultLimitsReadDeepChain(t *testing.T) {
	dir := newObjects(t)
	p, last := bigChain(512<<10, 30)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{MaxObjectBytes: 1 << 20})
	d, err := readBlob(t, s, last, 1<<20)
	if err != nil {
		t.Fatalf("30 deltas over a 512 KiB base: %v", err)
	}
	if len(d) != 512<<10+30 {
		t.Fatalf("got %d bytes", len(d))
	}
}

func TestDeltaWorkRefusesHostileChain(t *testing.T) {
	dir := newObjects(t)
	p, last := bigChain(512<<10, 30)
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{MaxObjectBytes: 1 << 20, MaxDeltaWork: 4 << 20})
	_, err := readBlob(t, s, last, 1<<20)
	wantMsg(t, "work", err, packfile.ErrLimit, "apply deltas")
}

func TestDefaultDepthIsGits(t *testing.T) {
	for _, tc := range []struct {
		k  int
		ok bool
	}{{4095, true}, {4096, false}} {
		dir := newObjects(t)
		p, contents := chainPack(tc.k)
		p.install(t, dir)
		s := mustOpen(t, dir, Limits{})
		last := contents[len(contents)-1]
		_, err := readBlob(t, s, oid(packfile.Blob, last), 1<<20)
		if tc.ok && err != nil {
			t.Errorf("depth %d: %v", tc.k, err)
		}
		if !tc.ok {
			wantMsg(t, "depth "+itoa(tc.k), err, packfile.ErrLimit)
		}
	}
}

func blobPack(content string) (*pb, packfile.ID) {
	p := newPB()
	p.base(packfile.Blob, []byte(content))
	return p, oid(packfile.Blob, []byte(content))
}

func packFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "pack", "pack-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMissRescanFindsPackInstalledAfterTheMiss(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	p, id := blobPack("installed between the miss and the scan")
	old := afterMiss
	afterMiss = func() { p.install(t, dir) }
	t.Cleanup(func() { afterMiss = old })
	d, err := readBlob(t, s, id, 1<<10)
	if err != nil || string(d) != "installed between the miss and the scan" {
		t.Fatalf("%q %v", d, err)
	}
}

func TestDeletedPacksAreDroppedAndClosed(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{MaxPacks: 3})
	var prev *pack
	for gen := 0; gen < 6; gen++ {
		for _, f := range packFiles(t, dir) {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
		body := "generation " + itoa(gen)
		p, id := blobPack(body)
		p.install(t, dir)
		d, err := readBlob(t, s, id, 1<<10)
		if err != nil || string(d) != body {
			t.Fatalf("generation %d: %q %v", gen, d, err)
		}
		if prev != nil {
			if _, err := prev.f.Stat(); err == nil {
				t.Fatalf("generation %d: the deleted pack is still open", gen)
			}
		}
		ps := s.packs.Load().list
		if len(ps) != 1 {
			t.Fatalf("generation %d: %d packs held", gen, len(ps))
		}
		prev = ps[0]
	}
}

func TestRefDeltaBaseInLaterPack(t *testing.T) {
	dir := newObjects(t)
	base := []byte("the base lives in a pack that arrives later")
	want := []byte("the delta result, over a base that arrives later")
	bp := newPB()
	bp.base(packfile.Blob, base)
	dp := newPB()
	dp.ref(packfile.Blob, oid(packfile.Blob, base), len(base), want)
	dp.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	if _, err := readBlob(t, s, oid(packfile.Blob, want), 1<<10); !errors.Is(err, packfile.ErrMissingBase) {
		t.Fatalf("before the base: %v", err)
	}
	bp.install(t, dir)
	d, err := readBlob(t, s, oid(packfile.Blob, want), 1<<10)
	if err != nil || !bytes.Equal(d, want) {
		t.Fatalf("after the base: %q %v", d, err)
	}
}

func TestClosedStoreRefuses(t *testing.T) {
	dir := newObjects(t)
	p, id := blobPack("closed")
	p.install(t, dir)
	s, err := Open(dir, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, _, err := s.Read(context.Background(), id, 100); !errors.Is(err, ErrClosed) {
		t.Errorf("Read: %v", err)
	}
	if _, _, err := s.Type(context.Background(), id); !errors.Is(err, ErrClosed) {
		t.Errorf("Type: %v", err)
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{1}, 100); !errors.Is(err, ErrClosed) {
		t.Errorf("Read of a miss: %v", err)
	}
	if n := len(s.packs.Load().list); n != 0 {
		t.Errorf("%d packs still published", n)
	}
}

// cancelAfter is a context whose Err reports Canceled from its n-th call on.
type cancelAfter struct {
	context.Context
	n atomic.Int64
}

func (c *cancelAfter) Err() error {
	if c.n.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func newCancelAfter(n int64) *cancelAfter {
	c := &cancelAfter{Context: context.Background()}
	c.n.Store(n)
	return c
}

// emptyBlocks is a zlib stream that never produces a byte: a header and n
// non-final empty stored blocks. compress/flate consumes them inside one Read.
func emptyBlocks(prefix []byte, n int) []byte {
	b := []byte{0x78, 0x01}
	if len(prefix) > 0 {
		b = append(b, 0, byte(len(prefix)), byte(len(prefix)>>8), ^byte(len(prefix)), ^byte(len(prefix)>>8))
		b = append(b, prefix...)
	}
	return append(b, bytes.Repeat([]byte{0, 0, 0, 0xff, 0xff}, n)...)
}

func within(t *testing.T, what string, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: still running after %v", what, d)
	}
}

func TestEmptyBlockStreamsHonourContextAndBound(t *testing.T) {
	// Loose, header never produced: Type and Read give up at the header bound.
	dir := newObjects(t)
	id := packfile.ID{0xab, 1}
	h := id.String()
	if err := os.MkdirAll(filepath.Join(dir, h[:2]), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, h[:2], h[2:]), emptyBlocks(nil, 2_000_000), 0o444); err != nil {
		t.Fatal(err)
	}
	s := mustOpen(t, dir, Limits{})
	within(t, "loose Type", 10*time.Second, func() {
		if _, _, err := s.Type(context.Background(), id); err == nil {
			t.Error("loose Type: accepted")
		}
		_, _, err := s.Type(newCancelAfter(4), id)
		wantMsg(t, "loose Type, canceled", err, context.Canceled)
	})

	// Loose, header then empty blocks: the compressed bound ends it.
	id2 := packfile.ID{0xac, 2}
	h = id2.String()
	if err := os.MkdirAll(filepath.Join(dir, h[:2]), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, h[:2], h[2:]), emptyBlocks([]byte("blob 1000\x00"), 2_000_000), 0o444); err != nil {
		t.Fatal(err)
	}
	within(t, "loose Read", 10*time.Second, func() {
		_, _, err := s.Read(context.Background(), id2, 1<<20)
		wantMsg(t, "loose bound", err, nil)
	})
	id3 := packfile.ID{0xae, 4}
	h = id3.String()
	if err := os.MkdirAll(filepath.Join(dir, h[:2]), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, h[:2], h[2:]), emptyBlocks([]byte("blob 4000000\x00"+string(bytes.Repeat([]byte{'x'}, 64))), 2_000_000), 0o444); err != nil {
		t.Fatal(err)
	}
	within(t, "loose cancel", 10*time.Second, func() {
		_, _, err := s.Read(newCancelAfter(6), id3, 5<<20)
		wantMsg(t, "loose cancel", err, context.Canceled)
	})

	// Packed: declared 4 MiB, then nothing but empty blocks.
	pd := newObjects(t)
	p := newPB()
	pid := packfile.ID{0xad, 3}
	p.add(pid, encHeader(int(packfile.Blob), 4<<20), emptyBlocks(nil, 1_200_000))
	p.install(t, pd)
	ps := mustOpen(t, pd, Limits{})
	within(t, "packed Read", 10*time.Second, func() {
		_, _, err := ps.Read(context.Background(), pid, 5<<20)
		wantMsg(t, "packed bound", err, packfile.ErrLimit, "compressed stream")
		_, _, err = ps.Read(newCancelAfter(6), pid, 5<<20)
		wantMsg(t, "packed cancel", err, context.Canceled)
	})
}

func TestBadPackIsReadOnce(t *testing.T) {
	dir := newObjects(t)
	p, id := blobPack("good")
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	bad := filepath.Join(dir, "pack", "pack-zzbad")
	if err := os.WriteFile(bad+".pack", append([]byte("PACK\x00\x00\x00\x02"), make([]byte, 24)...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad+".idx", append([]byte("\xfftOc\x00\x00\x00\x02"), make([]byte, 92)...), 0o644); err != nil {
		t.Fatal(err)
	}
	reads := 0
	old := sys.readAll
	swapReadAll(t, func(r io.Reader, n int64) ([]byte, error) { reads++; return old(r, n) })
	for i := 0; i < 5; i++ {
		_, _, err := s.Read(context.Background(), packfile.ID{0xee, byte(i)}, 100)
		wantMsg(t, "miss with a bad pack", err, packfile.ErrCorrupt)
		if errors.Is(err, packfile.ErrNotFound) {
			t.Fatal("a miss next to an unreadable pack answered absent")
		}
	}
	if reads != 1 {
		t.Errorf("the bad idx was read %d times, want 1", reads)
	}
	if d, err := readBlob(t, s, id, 100); err != nil || string(d) != "good" {
		t.Errorf("the good pack: %q %v", d, err)
	}
}

func TestSettledPackDirectoryIsNotListedAgain(t *testing.T) {
	dir := newObjects(t)
	for i := 0; i < 5000; i++ {
		if err := os.WriteFile(filepath.Join(dir, "pack", "pack-lone"+itoa(i)+".idx"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "pack"), old, old); err != nil {
		t.Fatal(err)
	}
	s := mustOpen(t, dir, Limits{})
	if !s.sig.settled {
		t.Fatal("an hour-old directory is not settled")
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{9}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("miss: %v", err)
	}
	if !s.sig.settled {
		t.Fatal("a settled, unchanged directory lost its signature")
	}
	p, id := blobPack("arrives in a settled directory")
	p.install(t, dir)
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "arrives in a settled directory" {
		t.Fatalf("changed directory not rescanned: %q %v", d, err)
	}
}

func TestIdxTotalBound(t *testing.T) {
	dir := newObjects(t)
	for i := 0; i < 2; i++ {
		p, _ := blobPack("pack " + itoa(i))
		p.install(t, dir)
	}
	var one int64
	for _, f := range packFiles(t, dir) {
		if filepath.Ext(f) == ".idx" {
			fi, _ := os.Stat(f)
			one = fi.Size()
		}
	}
	_, err := Open(dir, Limits{MaxIdxTotalBytes: one + one/2})
	wantMsg(t, "aggregate idx", err, packfile.ErrLimit, "pack indexes would hold")
	s, err := Open(dir, Limits{MaxIdxTotalBytes: 2 * one})
	if err != nil {
		t.Fatalf("exactly two idx files: %v", err)
	}
	s.Close()
}
