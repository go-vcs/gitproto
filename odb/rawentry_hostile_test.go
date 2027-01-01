package odb

// What a hostile or damaged repository, or concurrent calls, may cost through
// the raw entries and the reverse index.

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// waitMax bounds every wait below: a call that never answers is a failure, not
// a hung test.
const waitMax = 10 * time.Second

// hookRevOpen calls f at each opening of a .rev file.
func hookRevOpen(t *testing.T, f func()) {
	old := sys.open
	t.Cleanup(func() { sys.open = old })
	sys.open = func(root *os.Root, name string) (*os.File, error) {
		if strings.HasSuffix(name, ".rev") {
			f()
		}
		return old(root, name)
	}
}

// goodRev is the right .rev file of the pack handPack has just installed.
func goodRev(t *testing.T, dir string) []byte {
	t.Helper()
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	order, err := buildRev(p.idx)
	must(t, err)
	return revFile(order, p.idx.packSum)
}

func badRev(t *testing.T, dir string) []byte {
	b := goodRev(t, dir)
	b[len(b)-1] ^= 1
	return b
}

func recvErr(t *testing.T, what string, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(waitMax):
		t.Fatalf("%s: no answer", what)
		return nil
	}
}

// The compressed input read for a delta header is bounded by the 20 bytes
// wanted, not by the size the entry declares.
func TestDeltaHeaderInputBound(t *testing.T) {
	stream := append([]byte{0x78, 0x9c}, bytes.Repeat([]byte{0, 0, 0, 0xff, 0xff}, 4<<20/5)...) // empty stored blocks
	for _, declared := range []uint64{2, 20, 100, 1 << 20, 1 << 31} {
		dir := newObjects(t)
		p := newPB()
		b0 := p.base(packfile.Blob, []byte("base"))
		id := oid(packfile.Blob, []byte("victim"))
		off := int64(p.buf.Len())
		p.add(id, encHeader(6, declared), encOfs(uint64(off-b0)), stream)
		installTrusted(t, dir, p)
		s := mustOpen(t, dir, trusted())
		e, err := s.Locate(context.Background(), id)
		if err == nil {
			e.Close()
		}
		if !errors.Is(err, packfile.ErrLimit) {
			t.Errorf("declared %d: 4 MiB of input for a 20-byte header: %v, want ErrLimit", declared, err)
		}
	}
}

// That bound cuts a large valid delta, whose header must be read all the same.
func TestDeltaHeaderOfLargeDelta(t *testing.T) {
	rnd := rand.NewChaCha8([32]byte{1})
	random := make([]byte, 100<<10)
	rnd.Read(random)
	hdr := append(varint(1<<40), varint(1<<50)...)
	for name, body := range map[string][]byte{
		"random":       random,
		"compressible": bytes.Repeat([]byte("the same line again\n"), 5<<10),
		"text":         fmt.Appendf(nil, "%x", random),
	} {
		for _, level := range []int{zlib.NoCompression, zlib.BestSpeed, zlib.BestCompression, zlib.HuffmanOnly} {
			payload := append(bytes.Clone(hdr), body...)
			var z bytes.Buffer
			w, err := zlib.NewWriterLevel(&z, level)
			must(t, err)
			_, err = w.Write(payload)
			must(t, err)
			must(t, w.Close())

			dir := newObjects(t)
			p := newPB()
			b0 := p.base(packfile.Blob, []byte("base"))
			id := oid(packfile.Blob, []byte("victim"))
			off := int64(p.buf.Len())
			p.add(id, encHeader(6, uint64(len(payload))), encOfs(uint64(off-b0)), z.Bytes())
			installTrusted(t, dir, p)
			s := mustOpen(t, dir, trusted())
			e, err := s.Locate(context.Background(), id)
			if err != nil {
				t.Errorf("%s, level %d (%d stored bytes): %v", name, level, z.Len(), err)
				continue
			}
			if e.ResultSize != 1<<50 {
				t.Errorf("%s, level %d: ResultSize %d, want %d", name, level, e.ResultSize, uint64(1)<<50)
			}
			e.Close()
		}
	}
}

func TestRefusedRevIsReadOnce(t *testing.T) {
	ctx := context.Background()
	dir, _, _ := handPack(t)
	good := goodRev(t, dir)
	unsupported := bytes.Clone(good)
	unsupported[7] = 9 // version
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	before := s.idxTotal
	var opens int
	hookRevOpen(t, func() { opens++ })

	when := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"corrupt", badRev(t, dir), packfile.ErrCorrupt},
		{"unsupported", unsupported, ErrUnsupported},
	} {
		must(t, os.WriteFile(lastPack+".rev", tc.data, 0o644))
		when = when.Add(time.Minute)
		must(t, os.Chtimes(lastPack+".rev", when, when)) // a new file, whatever the clock's grain
		opens = 0
		for i := range 5 {
			if _, err := s.ObjectAt(ctx, p.name, 12); !errors.Is(err, tc.want) {
				t.Fatalf("%s, call %d: %v, want %v", tc.name, i, err, tc.want)
			}
		}
		if opens != 1 {
			t.Errorf("%s: 5 calls read the refused .rev %d times", tc.name, opens)
		}
		if s.idxTotal != before || p.idxBytes != before {
			t.Errorf("%s: a refusal left idxTotal %d idxBytes %d, want %d", tc.name, s.idxTotal, p.idxBytes, before)
		}
	}

	// repaired: accepted without opening the store again
	must(t, os.WriteFile(lastPack+".rev", good, 0o644))
	when = when.Add(time.Minute)
	must(t, os.Chtimes(lastPack+".rev", when, when))
	if _, err := s.ObjectAt(ctx, p.name, 12); err != nil {
		t.Fatalf("a repaired .rev is refused: %v", err)
	}
}

// A refused .rev that is removed no longer stands in the way; and a refusal of
// the idx itself, without any .rev, is remembered.
func TestRefusedRevRemoved(t *testing.T) {
	ctx := context.Background()
	dir, _, _ := handPack(t)
	must(t, os.WriteFile(lastPack+".rev", badRev(t, dir), 0o644))
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	if _, err := s.ObjectAt(ctx, p.name, 12); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("a bad .rev: %v", err)
	}
	must(t, os.Remove(lastPack+".rev"))
	if _, err := s.ObjectAt(ctx, p.name, 12); err != nil {
		t.Fatalf("after the bad .rev was removed: %v", err)
	}

	dup := newObjects(t)
	pk := newPB()
	a := pk.base(packfile.Blob, []byte("a"))
	pk.ids = append(pk.ids, packfile.ID{0x01})
	pk.offs = append(pk.offs, a)
	installTrusted(t, dup, pk)
	ds := mustOpen(t, dup, trusted())
	dp := ds.packs.Load().list[0]
	_, first := ds.revIndex(ctx, dp)
	_, second := ds.revIndex(ctx, dp)
	if !errors.Is(first, packfile.ErrCorrupt) || first != second {
		t.Fatalf("an idx refused twice: %v then %v, want the same error remembered", first, second)
	}
}

// An error that says nothing about the files is not remembered.
func TestRevFailureNotRemembered(t *testing.T) {
	dir, _, _ := handPack(t)
	must(t, os.WriteFile(lastPack+".rev", goodRev(t, dir), 0o644))
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	before := s.idxTotal

	ctx, cancel := context.WithCancel(context.Background())
	hookRevOpen(t, cancel) // the context ends while the file is read
	if _, err := s.ObjectAt(ctx, p.name, 12); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled while reading: %v", err)
	}
	boom := errors.New("boom")
	old := sys.open
	sys.open = func(*os.Root, string) (*os.File, error) { return nil, boom }
	if _, err := s.ObjectAt(context.Background(), p.name, 12); !errors.Is(err, boom) {
		t.Fatalf("failed open: %v", err)
	}
	sys.open = old
	if p.revBad != nil || s.idxTotal != before || p.revWait != nil {
		t.Fatalf("state left behind: revBad %v idxTotal %d (want %d) revWait %v", p.revBad, s.idxTotal, before, p.revWait)
	}
	if _, err := s.ObjectAt(context.Background(), p.name, 12); err != nil {
		t.Fatalf("the next call: %v", err)
	}
}

// blockedRev starts a call that stays in the opening of the .rev until release.
func blockedRev(t *testing.T, s *Store, p *pack, ctx context.Context) (opens *atomic.Int64, done <-chan error, release func()) {
	t.Helper()
	opens = &atomic.Int64{}
	gate := make(chan struct{})
	inside := make(chan struct{}, 64)
	hookRevOpen(t, func() { opens.Add(1); inside <- struct{}{}; <-gate })
	c := make(chan error, 1)
	go func() { _, err := s.revIndex(ctx, p); c <- err }()
	select {
	case <-inside:
	case <-time.After(waitMax):
		t.Fatal("the .rev is never opened")
	}
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	return opens, c, release
}

func TestRevIsMadeOnceForConcurrentCalls(t *testing.T) {
	dir, _, _ := handPack(t)
	must(t, os.WriteFile(lastPack+".rev", goodRev(t, dir), 0o644))
	probe := mustOpen(t, dir, Limits{})
	budget := probe.idxTotal + revBytes(4) // room for one reverse index
	s := mustOpen(t, dir, Limits{MaxIdxTotalBytes: budget})
	p := s.packs.Load().list[0]
	opens, first, release := blockedRev(t, s, p, context.Background())
	defer release()

	const n = 16
	rest := make(chan error, n)
	for range n {
		go func() { _, err := s.ObjectAt(context.Background(), p.name, 12); rest <- err }()
	}
	// one that gives up while it waits
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	quit := make(chan error, 1)
	go func() { _, err := s.revIndex(ctx, p); quit <- err }()
	if err := recvErr(t, "a waiter whose context ended", quit); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a waiter whose context ended: %v", err)
	}
	release()
	must(t, recvErr(t, "the call that makes it", first))
	for range n {
		must(t, recvErr(t, "a waiter", rest))
	}
	if got := opens.Load(); got != 1 {
		t.Errorf("%d calls read the .rev, want 1", got)
	}
	if s.idxTotal != budget {
		t.Errorf("idxTotal %d, want %d", s.idxTotal, budget)
	}
}

func TestRevWaiterTakesOver(t *testing.T) {
	dir, _, _ := handPack(t)
	must(t, os.WriteFile(lastPack+".rev", goodRev(t, dir), 0o644))
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	ctx, cancel := context.WithCancel(context.Background())
	opens, first, release := blockedRev(t, s, p, ctx)
	defer release()
	second := make(chan error, 1)
	go func() { _, err := s.revIndex(context.Background(), p); second <- err }()
	cancel()
	release()
	if err := recvErr(t, "the cancelled call", first); !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled call: %v", err)
	}
	must(t, recvErr(t, "the waiter", second))
	if got := opens.Load(); got != 2 {
		t.Errorf("the .rev was read %d times, want 2", got)
	}
}

// A pack dropped, or a store closed, while its reverse index is made: the budget
// is released once, and a late success is not charged to anyone.
func TestRevMadeWhilePackGoes(t *testing.T) {
	for _, how := range []string{"dropped, bad .rev", "dropped, good .rev", "closed"} {
		dir, _, _ := handPack(t)
		data := goodRev(t, dir)
		if strings.Contains(how, "bad") {
			data = badRev(t, dir)
		}
		must(t, os.WriteFile(lastPack+".rev", data, 0o644))
		s := mustOpen(t, dir, Limits{})
		p := s.packs.Load().list[0]
		if !p.acquire() {
			t.Fatal("acquire")
		}
		_, first, release := blockedRev(t, s, p, context.Background())
		if how == "closed" {
			must(t, s.Close())
		} else { // as scan does
			s.mu.Lock()
			delete(s.known, p.name)
			s.idxTotal -= p.idxBytes
			s.mu.Unlock()
			p.unref()
		}
		release()
		err := recvErr(t, how, first)
		if good := how == "dropped, good .rev"; (err == nil) != good {
			t.Errorf("%s: %v", how, err)
		}
		if s.idxTotal != 0 {
			t.Errorf("%s: idxTotal %d, want 0", how, s.idxTotal)
		}
		if how != "closed" { // a pack the store no longer lists is not charged
			p.rev.Store(nil)
			turn, err := s.takeRevTurn(p)
			if err != nil || turn.wait != nil || turn.charged != 0 || s.idxTotal != 0 {
				t.Errorf("%s: turn on a dropped pack: %+v %v idxTotal %d", how, turn, err, s.idxTotal)
			}
			s.endRevTurn(p, turn, nil)
		}
		p.unref()
		s.Close()
	}
}

// The store closed before the .rev is looked up.
func TestRevOnClosedRoot(t *testing.T) {
	dir, _, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	must(t, s.Close())
	opened := false
	hookRevOpen(t, func() { opened = true })
	r, err := s.revIndex(context.Background(), p)
	if r != nil || !errors.Is(s.mapClosed(err), ErrClosed) {
		t.Fatalf("revIndex on a closed store: %v %v", r, err)
	}
	if opened || p.revBad != nil {
		t.Fatalf("opened %v, remembered %v", opened, p.revBad)
	}

	// A refusal given when there was no .rev does not answer for a .rev that
	// cannot be looked at.
	p.revBad = &revRefusal{err: packfile.ErrCorrupt}
	if _, err := s.revIndex(context.Background(), p); !errors.Is(s.mapClosed(err), ErrClosed) {
		t.Fatalf("a failed look answered with the remembered refusal: %v", err)
	}
}

func TestRevSymlinkRefused(t *testing.T) {
	dir, _, _ := handPack(t)
	real := filepath.Join(t.TempDir(), "real")
	must(t, os.WriteFile(real, goodRev(t, dir), 0o644))
	if err := os.Symlink(real, lastPack+".rev"); err != nil {
		t.Skip(err)
	}
	s := mustOpen(t, dir, Limits{})
	if _, err := s.ObjectAt(context.Background(), s.packs.Load().list[0].name, 12); err == nil {
		t.Fatal("a .rev that is a symbolic link was followed")
	}
}

// Copies of an Entry share one reference, released by the first Close.
func TestEntryCopySharesReference(t *testing.T) {
	ctx := context.Background()
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	r0 := p.refs.Load()
	e, err := s.Locate(ctx, ids[0])
	must(t, err)
	c := *e
	must(t, c.VerifyCRC(ctx))
	if r := p.refs.Load(); r != r0+1 {
		t.Fatalf("refs %d with one entry open, want %d", r, r0+1)
	}
	must(t, e.Close())
	must(t, c.Close())
	if r := p.refs.Load(); r != r0 {
		t.Errorf("refs %d after two copies closed, want %d", r, r0)
	}
	if n := len(readAll(t, c.Raw())); n != 0 {
		t.Errorf("a copy reads %d bytes after the original was closed", n)
	}
	if err := c.VerifyCRC(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("VerifyCRC of the copy = %v, want ErrClosed", err)
	}
	if _, _, err := s.Read(ctx, ids[0], 1<<20); err != nil {
		t.Errorf("the store lost the object: %v", err)
	}
}

func TestEntryConcurrentClose(t *testing.T) {
	ctx := context.Background()
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	p := s.packs.Load().list[0]
	r0 := p.refs.Load()
	for i := range 2000 {
		e, err := s.Locate(ctx, ids[0])
		must(t, err)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 2 {
			wg.Go(func() { <-start; e.Close() })
		}
		close(start)
		wg.Wait()
		if r := p.refs.Load(); r != r0 {
			t.Fatalf("iteration %d: refs %d, want %d", i, r, r0)
		}
	}
}

// The last reference went between the look and the acquire.
func TestVerifyCRCOfClosedPack(t *testing.T) {
	p := &pack{}
	e := &Entry{ref: &entryRef{}}
	e.ref.p.Store(p) // refs is 0: the file is closed
	noPanic(t, "VerifyCRC of a closed pack", func() {
		if err := e.VerifyCRC(context.Background()); !errors.Is(err, ErrClosed) {
			t.Errorf("VerifyCRC = %v, want ErrClosed", err)
		}
	})
	if r := p.refs.Load(); r != 0 {
		t.Errorf("refs %d", r)
	}
}

// Locate, Raw, VerifyCRC and Entry.Close against Store.Close (for -race).
func TestEntriesAgainstStoreClose(t *testing.T) {
	ctx := context.Background()
	for round := range 50 {
		dir, ids, _ := handPack(t)
		s, err := Open(dir, Limits{})
		must(t, err)
		p := s.packs.Load().list[0]
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Go(func() {
				for i := range 20 {
					e, err := s.Locate(ctx, ids[(g+i)%len(ids)])
					if err != nil {
						if !errors.Is(err, ErrClosed) {
							t.Errorf("Locate: %v", err)
						}
						continue
					}
					if err := e.VerifyCRC(ctx); err != nil {
						t.Errorf("VerifyCRC of a held entry: %v", err)
					}
					var b bytes.Buffer
					if _, err := b.ReadFrom(e.Raw()); err != nil || int64(b.Len()) != e.DataLen {
						t.Errorf("Raw of a held entry: %d of %d bytes, %v", b.Len(), e.DataLen, err)
					}
					e.Close()
					s.ObjectAt(ctx, e.Pack, e.Offset)
				}
			})
		}
		s.Close()
		wg.Wait()
		if r := p.refs.Load(); r != 0 {
			t.Fatalf("round %d: refs %d after everything closed", round, r)
		}
	}
}
