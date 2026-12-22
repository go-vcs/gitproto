package odb

import (
	"bytes"
	"context"
	"hash/crc32"
	"sync"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// ReadLent hands out the cache's own bytes: reading again gives the same
// memory (nothing was copied), the content is the object's, and neither the
// lending reads nor the copies that Read hands out to other callers, however
// they scribble on them, ever change a byte of what was lent.
func TestReadLentSharesTheCacheAndNeverWritesIt(t *testing.T) {
	s, ids, want := chainStore(t, Limits{ReadCache: true})
	ctx := context.Background()
	for _, i := range []int{2, 1, 0} { // fills the delta cache, deepest first
		if _, _, err := s.Read(ctx, ids[i], 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	lent := map[int][]byte{}
	sum := map[int]uint32{}
	for i := range ids {
		ty, got, err := s.ReadLent(ctx, ids[i], 1<<20, nil)
		if err != nil || ty != packfile.Blob || !bytes.Equal(got, want[i]) {
			t.Fatalf("object %d: type %v err %v, content differs=%v", i, ty, err, !bytes.Equal(got, want[i]))
		}
		lent[i], sum[i] = got, crc32.ChecksumIEEE(got)
	}
	shared := 0
	for i := range ids {
		_, again, err := s.ReadLent(ctx, ids[i], 1<<20, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(again) > 0 && &again[0] == &lent[i][0] {
			shared++
		}
	}
	if shared == 0 {
		t.Fatal("no lent read shared the cache's bytes: nothing is lent")
	}
	// Owned reads, scribbled on, in parallel with more lending reads.
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < 20; r++ {
				for i := range ids {
					if w%2 == 0 {
						_, got, err := s.Read(ctx, ids[i], 1<<20)
						if err != nil {
							t.Error(err)
							return
						}
						for j := range got {
							got[j] ^= 0xff
						}
					} else if _, _, err := s.ReadLent(ctx, ids[i], 1<<20, nil); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	for i := range ids {
		if crc32.ChecksumIEEE(lent[i]) != sum[i] || !bytes.Equal(lent[i], want[i]) {
			t.Fatalf("object %d: the bytes lent from the cache changed", i)
		}
		_, fresh, err := s.Read(ctx, ids[i], 1<<20)
		if err != nil || !bytes.Equal(fresh, want[i]) {
			t.Fatalf("object %d: the cache holds changed bytes (%v)", i, err)
		}
	}
}

// The first lent read of a cold object, the one that decodes it and puts it in
// the cache, lends the cache's bytes too: the next lent read is the same memory.
func TestReadLentOfAColdObjectLendsTheCachedBytes(t *testing.T) {
	s, ids, want := chainStore(t, Limits{ReadCache: true})
	ctx := context.Background()
	_, first, err := s.ReadLent(ctx, ids[2], 1<<20, nil)
	if err != nil || !bytes.Equal(first, want[2]) {
		t.Fatalf("cold lent read: %v", err)
	}
	_, second, err := s.ReadLent(ctx, ids[2], 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if &first[0] != &second[0] {
		t.Fatal("the cold lent read returned a copy, not the cached bytes")
	}
}

// Read and ReadWithin return bytes the caller owns even when the cache holds
// the object: what they return is never the cache's memory.
func TestReadStillReturnsAnOwnedCopy(t *testing.T) {
	s, ids, _ := chainStore(t, Limits{ReadCache: true})
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := s.Read(ctx, ids[2], 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	_, lent, err := s.ReadLent(ctx, ids[2], 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, owned, err := s.Read(ctx, ids[2], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var work int64 = 1 << 40
	_, owned2, err := s.ReadWithin(ctx, ids[2], 1<<20, &work)
	if err != nil {
		t.Fatal(err)
	}
	if &owned[0] == &lent[0] || &owned2[0] == &lent[0] {
		t.Fatal("Read or ReadWithin returned the cache's own bytes")
	}
}

// ReadLent keeps the contract of ReadWithin: the limit and the work apply.
func TestReadLentHonoursLimitAndWork(t *testing.T) {
	s, ids, want := chainStore(t, Limits{ReadCache: true})
	ctx := context.Background()
	if _, _, err := s.ReadLent(ctx, ids[2], 1<<20, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadLent(ctx, ids[2], len(want[2])-1, nil); err == nil {
		t.Fatal("a lent read over the limit succeeded")
	}
	work := int64(len(want[2]) - 1)
	if _, _, err := s.ReadLent(ctx, ids[2], 1<<20, &work); err == nil {
		t.Fatal("a lent read over the work left succeeded")
	}
}

// ObjectCountHint is the sum of the packs' object counts: what chainStore put
// in, and zero for a store with no pack.
func TestObjectCountHint(t *testing.T) {
	s, ids, _ := chainStore(t, Limits{})
	if got := s.ObjectCountHint(); got != len(ids) {
		t.Errorf("hint %d, want %d", got, len(ids))
	}
	var empty Store
	if got := empty.ObjectCountHint(); got != 0 {
		t.Errorf("hint %d for a store that has not scanned", got)
	}
}
