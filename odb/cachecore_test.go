package odb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// These tests need no git binary, so they also run under -short, which is how
// the mutation sweep runs the suite.

type readResult struct {
	n   int
	err error
}

// readAtBounded runs p.ReadAt and fails the test, not the run, if it hangs.
func readAtBounded(t *testing.T, p *pack, n int, off int64) ([]byte, readResult) {
	t.Helper()
	buf := make([]byte, n)
	done := make(chan readResult, 1)
	go func() {
		got, err := p.ReadAt(buf, off)
		done <- readResult{got, err}
	}()
	select {
	case r := <-done:
		return buf, r
	case <-time.After(2 * time.Second):
		t.Fatalf("ReadAt(%d bytes at %d) did not return", n, off)
		return nil, readResult{}
	}
}

func cachedPack(t *testing.T, size int) (*pack, []byte) {
	t.Helper()
	data := make([]byte, size)
	rand.New(rand.NewSource(7)).Read(data)
	path := filepath.Join(t.TempDir(), "p.pack")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &pack{f: f, cached: true}, data
}

func TestBlockCacheReadAt(t *testing.T) {
	size := 2*blockSize + 100
	p, data := cachedPack(t, size)

	if _, r := readAtBounded(t, p, 4, -1); r.n != 0 || r.err != io.ErrUnexpectedEOF {
		t.Fatalf("negative offset: got %+v, want 0, ErrUnexpectedEOF", r)
	}

	// A read across a block boundary is the file's bytes.
	off := int64(blockSize - 10)
	buf, r := readAtBounded(t, p, 30, off)
	if r.n != 30 || r.err != nil || !bytes.Equal(buf, data[off:off+30]) {
		t.Fatalf("spanning read: %+v", r)
	}

	// The last bytes of the file: exact is a success, one more is EOF.
	buf, r = readAtBounded(t, p, 10, int64(size-10))
	if r.n != 10 || r.err != nil || !bytes.Equal(buf, data[size-10:]) {
		t.Fatalf("exact tail read: %+v", r)
	}
	buf, r = readAtBounded(t, p, 20, int64(size-10))
	if r.n != 10 || r.err != io.EOF || !bytes.Equal(buf[:10], data[size-10:]) {
		t.Fatalf("overlong tail read: %+v", r)
	}
	if _, r = readAtBounded(t, p, 4, int64(size)); r.n != 0 || r.err != io.EOF {
		t.Fatalf("read at the end: %+v", r)
	}
	if _, r = readAtBounded(t, p, 4, int64(size+blockSize)); r.n != 0 || r.err != io.EOF {
		t.Fatalf("read past the end: %+v", r)
	}
}

func TestBlockCacheReadsOnce(t *testing.T) {
	p, data := cachedPack(t, blockSize+500)
	calls := 0
	old := sys.readAt
	sys.readAt = func(f *os.File, b []byte, off int64) (int, error) {
		calls++
		return old(f, b, off)
	}
	t.Cleanup(func() { sys.readAt = old })

	for i := 0; i < 3; i++ {
		buf, r := readAtBounded(t, p, 16, 100)
		if r.err != nil || !bytes.Equal(buf, data[100:116]) {
			t.Fatalf("round %d: %+v", i, r)
		}
	}
	if calls != 1 {
		t.Fatalf("%d reads of the file for three reads of one block, want 1", calls)
	}
	// A request of a block or more bypasses the cache.
	buf, r := readAtBounded(t, p, blockSize, 0)
	if r.err != nil || !bytes.Equal(buf, data[:blockSize]) {
		t.Fatalf("big read: %+v", r)
	}
	if calls != 2 {
		t.Fatalf("a block-sized read made %d file reads in all, want 2", calls)
	}
}

func TestBlockCacheErrorsAreNotEOF(t *testing.T) {
	p, _ := cachedPack(t, blockSize+500)
	boom := errors.New("boom")
	old := sys.readAt
	sys.readAt = func(f *os.File, b []byte, off int64) (int, error) { return 0, boom }
	t.Cleanup(func() { sys.readAt = old })

	if _, r := readAtBounded(t, p, 8, 0); !errors.Is(r.err, boom) || r.n != 0 {
		t.Fatalf("read error: %+v, want boom", r)
	}
	// The failed read left no block behind: with the file back, it reads.
	sys.readAt = old
	if _, r := readAtBounded(t, p, 8, 0); r.err != nil || r.n != 8 {
		t.Fatalf("read after the error: %+v", r)
	}
}

func TestDeltaCacheUnit(t *testing.T) {
	c := newDeltaCache()
	p := &pack{}
	if _, _, ok := c.get(p, 1); ok {
		t.Fatal("empty cache answered")
	}

	// An entry of a fourth of the cache or more is not kept.
	c.put(p, 1, packfile.Blob, make([]byte, deltaCacheBytes/4+1))
	if _, _, ok := c.get(p, 1); ok || c.bytes != 0 {
		t.Fatalf("oversized entry kept (bytes=%d)", c.bytes)
	}
	c.put(p, 2, packfile.Blob, make([]byte, deltaCacheBytes/4))
	if _, _, ok := c.get(p, 2); !ok {
		t.Fatal("an entry of exactly a fourth was refused")
	}

	// A second put of a key keeps the first data and counts it once.
	c = newDeltaCache()
	c.put(p, 1, packfile.Blob, []byte("first"))
	c.put(p, 2, packfile.Blob, []byte("other"))
	c.put(p, 1, packfile.Tree, []byte("second one"))
	ty, d, ok := c.get(p, 1)
	if !ok || ty != packfile.Blob || string(d) != "first" {
		t.Fatalf("got %v %q %v, want the first put", ty, d, ok)
	}
	if c.bytes != 10 || c.ll.Len() != 2 {
		t.Fatalf("bytes=%d entries=%d, want 10 and 2", c.bytes, c.ll.Len())
	}
	// The re-put moved key 1 to the front: filling the cache evicts key 2 first.
	c.put(p, 3, packfile.Blob, []byte("x"))
	c.get(p, 1)
	big := make([]byte, deltaCacheBytes/4)
	for i := int64(10); i < 14; i++ {
		c.put(p, i, packfile.Blob, big)
	}
	if c.bytes > deltaCacheBytes {
		t.Fatalf("cache holds %d bytes, over its %d bound", c.bytes, deltaCacheBytes)
	}
	if _, _, ok := c.get(p, 2); ok {
		t.Fatal("the least recently used entry survived")
	}
}

// chainStore is a store over a hand-built pack with a base and two links.
func chainStore(t *testing.T, l Limits) (*Store, [3]packfile.ID, [3][]byte) {
	t.Helper()
	base := bytes.Repeat([]byte("base line of the chain\n"), 20)
	d1 := append(append([]byte(nil), base...), "one\n"...)
	d2 := append(append([]byte(nil), d1...), "two\n"...)
	p := newPB()
	o0 := p.base(packfile.Blob, base)
	o1 := p.ofs(packfile.Blob, o0, len(base), d1)
	p.ofs(packfile.Blob, o1, len(d1), d2)
	dir := newObjects(t)
	p.install(t, dir)
	return mustOpen(t, dir, l), [3]packfile.ID{p.ids[0], p.ids[1], p.ids[2]}, [3][]byte{base, d1, d2}
}

func TestReadPackedCachesWithoutSharing(t *testing.T) {
	for _, cache := range []bool{false, true} {
		s, ids, want := chainStore(t, Limits{ReadCache: cache})
		ctx := context.Background()
		// Deepest first, then the middle (which starts from a cached link),
		// then the base, then everything again.
		for _, i := range []int{2, 1, 0, 2, 1, 0} {
			ty, got, err := s.Read(ctx, ids[i], 1<<20)
			if err != nil || ty != packfile.Blob || !bytes.Equal(got, want[i]) {
				t.Fatalf("cache=%v object %d: type %v err %v, content differs=%v", cache, i, ty, err, !bytes.Equal(got, want[i]))
			}
			for j := range got {
				got[j] ^= 0xff
			}
		}
	}
}

func TestReadPackedCachedObjectHonoursLimit(t *testing.T) {
	s, ids, want := chainStore(t, Limits{ReadCache: true})
	ctx := context.Background()
	if _, _, err := s.Read(ctx, ids[2], 1<<20); err != nil {
		t.Fatal(err)
	}
	// Now cached: the caller's limit still applies, at the byte.
	if _, _, err := s.Read(ctx, ids[2], len(want[2])-1); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("limit one under the size, cached: %v, want ErrLimit", err)
	}
	if _, got, err := s.Read(ctx, ids[2], len(want[2])); err != nil || !bytes.Equal(got, want[2]) {
		t.Fatalf("limit at the size, cached: %v", err)
	}
}

func TestReadPackedCachedObjectChargesTheCallersWork(t *testing.T) {
	s, ids, want := chainStore(t, Limits{ReadCache: true})
	ctx := context.Background()
	if _, _, err := s.Read(ctx, ids[2], 1<<20); err != nil {
		t.Fatal(err)
	}
	work := int64(len(want[2]) - 1)
	if _, _, err := s.ReadWithin(ctx, ids[2], 1<<20, &work); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("a cached object over the caller's work left: %v, want ErrLimit", err)
	}
	work = int64(len(want[2]))
	if _, _, err := s.ReadWithin(ctx, ids[2], 1<<20, &work); err != nil {
		t.Fatalf("a cached object within the work left: %v", err)
	}
	if work != 0 {
		t.Fatalf("work left %d, want 0: the cached read was not charged", work)
	}
}

// A read starts from the nearest cached link of its chain: with the link
// below the object cached, the shared work counter is charged for one delta
// applied, not for all of them.
func TestReadPackedStartsFromACachedLink(t *testing.T) {
	base := bytes.Repeat([]byte("base line of the chain\n"), 20)
	want := [][]byte{base}
	p := newPB()
	offs := []int64{p.base(packfile.Blob, base)}
	for i := 1; i <= 3; i++ {
		next := append(append([]byte(nil), want[i-1]...), "link\n"...)
		offs = append(offs, p.ofs(packfile.Blob, offs[i-1], len(want[i-1]), next))
		want = append(want, next)
	}
	dir := newObjects(t)
	p.install(t, dir)
	ctx := context.Background()
	const huge = int64(1) << 40
	spent := func(s *Store) int64 {
		work := huge
		_, got, err := s.ReadWithin(ctx, p.ids[3], 1<<20, &work)
		if err != nil || !bytes.Equal(got, want[3]) {
			t.Fatalf("read: %v", err)
		}
		return huge - work
	}
	cold := spent(mustOpen(t, dir, Limits{ReadCache: true}))
	s := mustOpen(t, dir, Limits{ReadCache: true})
	if _, _, err := s.Read(ctx, p.ids[2], 1<<20); err != nil {
		t.Fatal(err)
	}
	warm := spent(s)
	if warm >= cold {
		t.Fatalf("with the link cached the read was charged %d, cold %d: the cached link was not used", warm, cold)
	}
}
