package packfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
)

// spyFile records what pass two does to the pack file.
type spyFile struct {
	packFile
	reads  *[]int64
	writes *int
}

func (f spyFile) ReadAt(p []byte, off int64) (int, error) {
	*f.reads = append(*f.reads, off)
	return f.packFile.ReadAt(p, off)
}

func (f spyFile) WriteAt(p []byte, off int64) (int, error) {
	*f.writes++
	return f.packFile.WriteAt(p, off)
}

func spy(t *testing.T) (reads *[]int64, writes *int) {
	t.Helper()
	restore(t)
	real := openTemp
	reads, writes = new([]int64), new(int)
	openTemp = func(dir, pat string) (packFile, error) {
		f, err := real(dir, pat)
		if err != nil {
			return nil, err
		}
		return spyFile{f, reads, writes}, nil
	}
	return reads, writes
}

// A bound on live memory is checked before the entry is inflated, not after:
// nothing is read back from the pack file once it is exceeded.
func TestLiveBoundIsCheckedBeforeInflating(t *testing.T) {
	base := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1024
	edited := append(append([]byte(nil), base...), bytes.Repeat([]byte("xyz"), 300)...)
	pack := buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), edited)},
	)
	deltaAt := int64(len(buildPack(pobj{typ: 3, data: base})) - 20)

	// The base alone does not fit: the pack file is not read.
	reads, _ := spy(t)
	_, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), mapStore{}, Limits{MaxLiveBytes: 500})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("base over the bound: %v", err)
	}
	if len(*reads) != 0 {
		t.Errorf("the pack file was read %d times after the bound was exceeded", len(*reads))
	}

	// The base fits, its delta payload does not: only the base is read.
	*reads = (*reads)[:0]
	_, err = Index(context.Background(), bytes.NewReader(pack), t.TempDir(), mapStore{}, Limits{MaxLiveBytes: 3500}) // the tables (16 rows of 88 bytes, the id table, the reserve: ~1.9 KiB) are charged too
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("payload over the bound: %v", err)
	}
	if len(*reads) == 0 {
		t.Fatal("the base was never read: the bound was hit too early to say anything")
	}
	for _, off := range *reads {
		if off >= deltaAt {
			t.Errorf("read at %d, in the delta that was over the bound (starts at %d)", off, deltaAt)
		}
	}
}

// A thin base over the live bound is not appended to the pack.
func TestThinBaseOverLiveBoundIsNotAppended(t *testing.T) {
	_, writes := spy(t)
	st := mapStore{}
	tb := bytes.Repeat([]byte("t"), 60)
	id := st.add(Blob, tb)
	res := append(append([]byte(nil), tb...), "0123456789"...)
	pack := buildPack(pobj{typ: typeRefDelta, ref: id, data: insertDelta(len(tb), res)})
	_, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{MaxLiveBytes: 30})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("got %v", err)
	}
	if *writes != 0 {
		t.Errorf("%d writes at an offset, a base was appended past the bound", *writes)
	}
}

// Two thin bases of which one is what the delta on the other builds: the
// object would be in the pack twice.
func TestThinBaseBuiltByAnotherDeltaIsADuplicate(t *testing.T) {
	st := mapStore{}
	x := bytes.Repeat([]byte("x"), 60)
	idX := st.add(Blob, x)
	var z []byte
	var idZ ID
	for i := 0; ; i++ {
		z = append(append([]byte(nil), x...), fmt.Sprint("-", i)...)
		idZ = blobID(z)
		if bytes.Compare(idX[:], idZ[:]) < 0 {
			break
		}
		if i > 1000 {
			t.Fatal("no suitable object")
		}
	}
	st.add(Blob, z)
	d := append(append([]byte(nil), z...), "!"...)
	first := pobj{typ: typeRefDelta, ref: idX, data: insertDelta(len(x), z)}
	pack := buildPack(first, pobj{typ: typeRefDelta, ref: idZ, data: insertDelta(len(z), d)})
	secondAt := int64(len(buildPack(first)) - 20)
	reads, _ := spy(t)
	res, _, err := index(t, pack, st, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	// Z is built by the first delta, so the store's copy is not appended (it
	// would be in the pack twice): only X is.
	if res.Appended != 1 || res.Objects != 3 {
		t.Errorf("appended %d, objects %d, want 1 and 3", res.Appended, res.Objects)
	}
	// The second delta is resolved once, from the result of the first; the
	// other reads are the comparison of Z with the store's copy (the store
	// holds it) and the pass that checks the stored pack. A second resolution
	// of the delta on the duplicate would add one more.
	n := 0
	for _, off := range *reads {
		if off >= secondAt {
			n++
		}
	}
	if n != 3 {
		t.Errorf("the delta on the duplicate was read %d times, want 3", n)
	}
}
