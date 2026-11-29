package packfile

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"
)

var errBoom = errors.New("injected failure")

// faultFile fails its k-th operation (any kind) with errBoom.
type faultFile struct {
	packFile
	n  *int
	at int
}

func (f faultFile) hit() bool { *f.n++; return *f.n == f.at }

func (f faultFile) Write(p []byte) (int, error) {
	if f.hit() {
		return 0, errBoom
	}
	return f.packFile.Write(p)
}
func (f faultFile) ReadAt(p []byte, off int64) (int, error) {
	if f.hit() {
		return 0, errBoom
	}
	return f.packFile.ReadAt(p, off)
}
func (f faultFile) WriteAt(p []byte, off int64) (int, error) {
	if f.hit() {
		return 0, errBoom
	}
	return f.packFile.WriteAt(p, off)
}
func (f faultFile) Truncate(n int64) error {
	if f.hit() {
		return errBoom
	}
	return f.packFile.Truncate(n)
}
func (f faultFile) Sync() error {
	if f.hit() {
		return errBoom
	}
	return f.packFile.Sync()
}

// Close fails after closing: a failed close still releases the descriptor
// (Windows cannot remove a file that is open).
func (f faultFile) Close() error {
	err := f.packFile.Close()
	if f.hit() {
		return errBoom
	}
	return err
}
func (f faultFile) Stat() (os.FileInfo, error) {
	if f.hit() {
		return nil, errBoom
	}
	return f.packFile.Stat()
}

// readFaultFile is a faultFile whose Close never fails: the error of closing a
// file that was only read carries nothing to report.
type readFaultFile struct{ faultFile }

func (f readFaultFile) Close() error { return f.faultFile.packFile.Close() }

// faultPack is a pack with a plain blob, an OFS delta, a tree, a commit and a
// thin REF delta, and the store the thin base is in.
func faultPack(t *testing.T) ([]byte, Store) {
	t.Helper()
	base := bytes.Repeat([]byte("0123456789abcdef"), 40)
	edited := append(append([]byte(nil), base...), "tail"...)
	bid := blobID(base)
	tree := append([]byte("100644 f\x00"), bid[:]...)
	idTree := hashObject(Tree, tree)
	ident := "A <a@b.c> 1700000000 +0000"
	commit := []byte("tree " + idTree.String() + "\nauthor " + ident + "\ncommitter " + ident + "\n\nm\n")
	st := mapStore{}
	tb := []byte("a base only the store has, long enough to be worth a delta")
	idTB := st.add(Blob, tb)
	tedit := append(append([]byte(nil), tb...), " and edited"...)
	return buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(base), edited)},
		pobj{typ: 2, data: tree},
		pobj{typ: 1, data: commit},
		pobj{typ: typeRefDelta, ref: idTB, data: insertDelta(len(tb), tedit)},
	), st
}

func restore(t *testing.T) {
	t.Helper()
	ot, op, rn := openTemp, openPack, rename
	t.Cleanup(func() { openTemp, openPack, rename = ot, op, rn })
}

// TestIOFailures makes the k-th file operation fail, for every k, and wants
// the injected error back and an empty directory: no I/O error is swallowed.
func TestIOFailures(t *testing.T) {
	restore(t)
	pack, st := faultPack(t)
	ioSweep(t, pack, st)
	// Entries longer than the 4 KiB read buffer are read back in several
	// steps, so a failure after the first one is not the inflater's to see.
	rnd := rand.New(rand.NewSource(7))
	big := make([]byte, 20000)
	rnd.Read(big)
	edit := make([]byte, 20000)
	rnd.Read(edit)
	ioSweep(t, buildPack(
		pobj{typ: 3, data: big},
		pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(big), edit)},
	), mapStore{})
}

func ioSweep(t *testing.T, pack []byte, st Store) {
	t.Helper()
	realTemp, realRename := openTemp, rename
	// Each kind of operation is failed on its own, so that the k-th rename
	// is reached even though the k-th file operation would have failed first.
	for _, kind := range []string{"file", "create", "rename"} {
		for k := 1; ; k++ {
			n, creates, renames := 0, 0, 0
			at := 0
			if kind == "file" {
				at = k
			}
			openTemp = func(dir, pat string) (packFile, error) {
				creates++
				if kind == "create" && creates == k {
					return nil, errBoom
				}
				f, err := realTemp(dir, pat)
				if err != nil {
					return nil, err
				}
				return faultFile{f, &n, at}, nil
			}
			rename = func(a, b string) error {
				renames++
				if kind == "rename" && renames == k {
					return errBoom
				}
				return realRename(a, b)
			}
			dir := t.TempDir()
			_, err := Index(context.Background(), bytes.NewReader(pack), dir, st, Limits{})
			if err == nil {
				reached := map[string]bool{"file": n >= k, "create": creates >= k, "rename": renames >= k}[kind]
				if reached {
					// The k-th operation ran and its failure was swallowed.
					t.Errorf("%s k=%d: an injected failure was swallowed", kind, k)
					continue
				}
				if k < 2 {
					t.Fatalf("%s k=%d: no operation failed, the sweep is empty", kind, k)
				}
				break
			}
			if !errors.Is(err, errBoom) {
				t.Errorf("%s k=%d: %v", kind, k, err)
			}
			if ents, _ := os.ReadDir(dir); len(ents) != 0 {
				names := []string{}
				for _, e := range ents {
					names = append(names, e.Name())
				}
				t.Errorf("%s k=%d: left %v", kind, k, names)
			}
			if k > 400 {
				t.Fatal("sweep does not end")
			}
		}
	}
}

// TestIOFailuresWalk does the same for Walk.
func TestIOFailuresWalk(t *testing.T) {
	restore(t)
	pack, st := faultPack(t)
	res := mustIndex(t, pack, st, Limits{})
	realOpen := openPack
	if _, err := os.Stat(res.PackPath); err != nil {
		t.Fatal(err)
	}
	for k := 1; ; k++ {
		n, opens := 0, 0
		openPack = func(p string) (packFile, error) {
			opens++
			if opens == k {
				return nil, errBoom
			}
			f, err := realOpen(p)
			if err != nil {
				return nil, err
			}
			return readFaultFile{faultFile{f, &n, k}}, nil
		}
		seen := 0
		err := res.Walk(context.Background(), func(ID, Type, []byte) error { seen++; return nil })
		if err == nil {
			if n >= k || opens >= k {
				t.Errorf("k=%d: an injected failure was swallowed", k)
				continue
			}
			if k < 3 {
				t.Fatalf("k=%d: nothing failed", k)
			}
			if seen != 6 {
				t.Errorf("walk saw %d objects, want 6", seen)
			}
			break
		}
		if !errors.Is(err, errBoom) {
			t.Errorf("k=%d: %v", k, err)
		}
		if k > 200 {
			t.Fatal("sweep does not end")
		}
	}
	// A callback error is returned, at the first and at a later object.
	for stop := 1; stop <= 6; stop++ {
		c := 0
		err := res.Walk(context.Background(), func(ID, Type, []byte) error {
			c++
			if c == stop {
				return errBoom
			}
			return nil
		})
		if !errors.Is(err, errBoom) {
			t.Errorf("stop at %d: %v", stop, err)
		}
	}
	openPack = realOpen
	// A cancelled context stops the walk.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := 0
	if err := res.Walk(ctx, func(ID, Type, []byte) error { called++; return nil }); !errors.Is(err, context.Canceled) || called != 0 {
		t.Errorf("cancelled: %v after %d objects", err, called)
	}
	// The pack is gone.
	os.Remove(res.PackPath)
	openPack = realOpen
	if err := res.Walk(context.Background(), func(ID, Type, []byte) error { return nil }); err == nil {
		t.Error("missing pack: no error")
	}
	_ = filepath.Join
}

type boomReader struct {
	r  *bytes.Reader
	at int
	n  int
}

func (b *boomReader) Read(p []byte) (int, error) {
	b.n++
	if b.n == b.at {
		return 0, errBoom
	}
	return b.r.Read(p[:min(len(p), 1)])
}

// TestSourceFailures: the source fails at every byte, and the error comes back.
func TestSourceFailures(t *testing.T) {
	pack, st := faultPack(t)
	for k := 1; k <= len(pack); k++ {
		var err error
		dir := t.TempDir()
		within(t, 20*time.Second, func() {
			_, err = Index(context.Background(), &boomReader{r: bytes.NewReader(pack), at: k}, dir, st, Limits{})
		})
		if !errors.Is(err, errBoom) {
			t.Fatalf("source fails at byte %d: %v", k, err)
		}
	}
	// And a truncated source, at every length, is refused as corrupt.
	for k := 0; k < len(pack); k++ {
		_, err := Index(context.Background(), iotest.OneByteReader(bytes.NewReader(pack[:k])), t.TempDir(), st, Limits{})
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("truncated at %d: %v", k, err)
		}
	}
}

type boomStore struct{ Store }

func (boomStore) Type(context.Context, ID) (Type, bool, error)        { return 0, false, errBoom }
func (boomStore) Read(context.Context, ID, int) (Type, []byte, error) { return 0, nil, errBoom }

func TestStoreFailure(t *testing.T) {
	pack, st := faultPack(t)
	if _, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), boomStore{st}, Limits{}); !errors.Is(err, errBoom) {
		t.Errorf("store failure: %v", err)
	}
}
