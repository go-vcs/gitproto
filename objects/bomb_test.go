package objects

import (
	"errors"
	"runtime"
	"strings"
	"testing"
)

// The bomb tests assert a REFUSAL (ErrLimit) at a bound lowered for the test,
// so that they cost kilobytes; CI runs them under GOMEMLIMIT (-run Bomb).

func lower(t *testing.T, obj, entries, headers int) {
	o, e, h := maxObjectBytes, maxTreeEntries, maxHeaders
	maxObjectBytes, maxTreeEntries, maxHeaders = obj, entries, headers
	t.Cleanup(func() { maxObjectBytes, maxTreeEntries, maxHeaders = o, e, h })
}

func heapGrowth(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

func TestBombObjectSize(t *testing.T) {
	lower(t, 1<<10, MaxTreeEntries, MaxHeaders)
	big := make([]byte, 1<<10+1)
	for name, f := range map[string]func() error{
		"commit": func() error { _, err := DecodeCommit(big); return err },
		"tag":    func() error { _, err := DecodeTag(big); return err },
		"tree":   func() error { _, err := DecodeTree(big); return err },
	} {
		// TotalAlloc is process-wide, so one run can carry another
		// goroutine's allocations; the minimum of several runs is the
		// refusal's own cost.
		var err error
		n := ^uint64(0)
		for i := 0; i < 7; i++ {
			n = min(n, heapGrowth(func() { err = f() }))
		}
		if !errors.Is(err, ErrLimit) || n > 4<<10 {
			t.Errorf("%s: err = %v after allocating %d bytes", name, err, n)
		}
	}
	if err := checkSize(maxObjectBytes); err != nil {
		t.Error("an object exactly at the bound refused")
	}
}

func TestBombTreeEntries(t *testing.T) {
	lower(t, MaxObjectBytes, 100, MaxHeaders)
	ent := "100644 f\x00" + strings.Repeat("\x01", 20)
	if _, err := DecodeTree([]byte(strings.Repeat(ent, 100))); err != nil {
		t.Fatalf("100 entries: %v", err)
	}
	in := []byte(strings.Repeat(ent, 1_000_000))
	var err error
	n := heapGrowth(func() { _, err = DecodeTree(in) })
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v", err)
	}
	if n > 64<<10 {
		t.Fatalf("a refused tree cost %d bytes: the bound is not early", n)
	}
}

func TestBombParents(t *testing.T) {
	lower(t, MaxObjectBytes, 50, MaxHeaders)
	s := "tree " + fzID + "\n" + strings.Repeat("parent "+fzID+"\n", 51) + "author A <a> 1 +0000\ncommitter C <c> 2 +0000\n\n"
	if _, err := DecodeCommit([]byte(s)); !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v", err)
	}
}

func TestBombHeaders(t *testing.T) {
	lower(t, MaxObjectBytes, MaxTreeEntries, 10)
	s := "tree " + fzID + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0000\n"
	if _, err := DecodeCommit([]byte(s + strings.Repeat("k v\n", 10) + "\n")); err != nil {
		t.Fatalf("10 headers: %v", err)
	}
	if _, err := DecodeCommit([]byte(s + strings.Repeat("k v\n", 11) + "\n")); !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v", err)
	}
}

// A very long continuation chain is bounded by the object size alone.
func TestBombContinuationLines(t *testing.T) {
	lower(t, 1<<16, MaxTreeEntries, MaxHeaders)
	s := "tree " + fzID + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0000\nk v\n" + strings.Repeat(" x\n", 1<<15) + "\nm"
	if _, err := DecodeCommit([]byte(s)); !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v", err)
	}
}

func TestBombAmplification(t *testing.T) {
	// A tree of 100k one-byte-name entries (the worst ratio: 29 input bytes
	// become a 48-byte Entry and an 8-byte name, with slice growth on top) costs
	// a bounded multiple of its input, in total allocation.
	ent := "100644 f\x00" + strings.Repeat("\x01", 20)
	in := []byte(strings.Repeat(ent, 100_000))
	n := heapGrowth(func() {
		if _, err := DecodeTree(in); err != nil {
			t.Fatal(err)
		}
	})
	if n > uint64(len(in))*12 {
		t.Fatalf("a %d byte tree cost %d bytes", len(in), n)
	}
}
