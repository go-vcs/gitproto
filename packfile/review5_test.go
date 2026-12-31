package packfile

// Round 5 of the security review: each test is a reproduction that failed at
// f0c4e23 and asserts the CORRECT behaviour.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/rand"
	"os"
	"testing"
	"time"
)

type r5CountFile struct {
	packFile
	n *int64
}

func (c r5CountFile) Write(p []byte) (int, error) {
	*c.n += int64(len(p))
	return c.packFile.Write(p)
}

// R5-1: MaxQuarantineBytes is charged AFTER the received stream was written:
// the quarantine receives the whole pack (up to MaxPackBytes) whatever the
// bound says.
func TestR5QuarantineBoundDuringReception(t *testing.T) {
	old := openTemp
	defer func() { openTemp = old }()
	var written int64
	openTemp = func(dir, pattern string) (packFile, error) {
		f, err := old(dir, pattern)
		if err != nil {
			return nil, err
		}
		return r5CountFile{f, &written}, nil
	}
	big := make([]byte, 16<<20)
	rand.New(rand.NewSource(5)).Read(big)
	pack := fastPack([]pobj{{typ: 3, data: big}})
	lim := Limits{MaxQuarantineBytes: 1 << 20, MaxTotalBytes: 1 << 30, MaxLiveBytes: 1 << 30}
	res, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim)
	if !errors.Is(err, ErrLimit) || res != nil {
		t.Fatalf("a %d-byte pack under MaxQuarantineBytes %d: err %v", len(pack), lim.MaxQuarantineBytes, err)
	}
	if written > lim.MaxQuarantineBytes {
		t.Errorf("%d bytes were written to the quarantine before the refusal, MaxQuarantineBytes is %d", written, lim.MaxQuarantineBytes)
	}
}

// R5-2: a Walk that overruns the push's deadline in its last object returns nil.
func TestR5WalkOverrunIsAnError(t *testing.T) {
	pack := buildPack(pobj{typ: 3, data: []byte("slow consumer")})
	// 2 s of Timeout leaves indexing room under -race; the callback then
	// sleeps to a point past the deadline Index recorded.
	const timeout = 2 * time.Second
	res, _, err := index(t, pack, nil, Limits{Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	err = res.Walk(context.Background(), func(ID, Type, []byte) error {
		time.Sleep(time.Until(res.ix.deadline) + 300*time.Millisecond)
		return nil
	})
	if err == nil {
		t.Errorf("a Walk that ended after the deadline returned nil")
	}
}

// R5-2b: a Walk STARTED after the deadline, over a pack of no object, returns nil.
func TestR5WalkAfterDeadlineEmptyPack(t *testing.T) {
	// The Timeout must dwarf the time index() takes even under -race on a loaded
	// runner (100 ms did not: the empty pack itself timed out), and the sleep
	// ends past the deadline Index recorded. A clock read before index() is not
	// that deadline: Index starts its own after the helper made its directory,
	// and a runner that took over 200 ms to do so started the Walk in time.
	const timeout = 3 * time.Second
	res, _, err := index(t, buildPack(), nil, Limits{Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(res.ix.deadline) + 200*time.Millisecond)
	if err := res.Walk(context.Background(), func(ID, Type, []byte) error { return nil }); err == nil {
		t.Errorf("a Walk started after the deadline returned nil")
	}
}

// R5-3: a delta that rebuilds an appended thin base (dupBase) is not walked:
// its OFS_DELTA child is never resolved, and the verdict depends on id order.
func TestR5DupBaseWithOfsChildDependsOnIDOrder(t *testing.T) {
	for _, bFirst := range []bool{false, true} {
		st := mapStore{}
		y := bytes.Repeat([]byte("r5"), 40)
		idY := st.add(Blob, y)
		var b []byte
		var idB ID
		for i := 0; ; i++ {
			b = append(append([]byte(nil), y...), fmt.Sprint("+", i)...)
			idB = blobID(b)
			if (bytes.Compare(idB[:], idY[:]) < 0) == bFirst {
				break
			}
		}
		st.add(Blob, b)
		d := append(append([]byte(nil), b...), "?"...)
		e := append(append([]byte(nil), b...), "!"...)
		pack := buildPack(
			pobj{typ: typeRefDelta, ref: idY, data: insertDelta(len(y), b)},
			pobj{typ: typeOfsDelta, base: 0, data: insertDelta(len(b), d)},
			pobj{typ: typeRefDelta, ref: idB, data: insertDelta(len(b), e)})
		res, _, err := index(t, pack, st, Limits{})
		if err != nil || res == nil {
			t.Errorf("id(B) < id(Y) is %v: %v", bFirst, err)
		}
	}
}

// r5WeakHash ignores the byte 0xEE: two contents that differ by it collide and
// the detection says nothing, as for a collision SHA-1DC does not know.
type r5WeakHash struct{ hash.Hash }

func (w r5WeakHash) Write(p []byte) (int, error) {
	w.Hash.Write(bytes.ReplaceAll(p, []byte{0xEE}, nil))
	return len(p), nil
}

func (w r5WeakHash) CollisionResistantSum(b []byte) ([]byte, bool) { return w.Hash.Sum(b), false }

// R5-4: the store comparison (the belt) skips a dupBase entry: a delta result
// that has the id of an appended thin base and ANOTHER content is accepted, in
// one order of the ids only.
func TestR5CollisionBeltSkipsDupBase(t *testing.T) {
	old := newObjectHash
	defer func() { newObjectHash = old }()
	// The header is hashed with the length of the content WITHOUT the ignored
	// byte, so that the two contents have one id.
	newObjectHash = func(typ Type, n int) hash.Hash {
		return r5WeakHash{sha1.New()}
	}
	weakID := func(data []byte) ID {
		h := newObjectHash(Blob, len(data))
		h.Write(data)
		var id ID
		h.Sum(id[:0])
		return id
	}
	for _, zFirst := range []bool{false, true} {
		st := mapStore{}
		x := bytes.Repeat([]byte("r5"), 40)
		idX := weakID(x)
		st[idX] = struct {
			t Type
			b []byte
		}{Blob, x}
		var z []byte
		var idZ ID
		for i := 0; ; i++ {
			z = append(append([]byte(nil), x...), fmt.Sprint("+", i)...)
			idZ = weakID(z)
			if (bytes.Compare(idZ[:], idX[:]) < 0) == zFirst {
				break
			}
		}
		st[idZ] = struct {
			t Type
			b []byte
		}{Blob, z}
		evil := append(append([]byte(nil), z...), 0xEE) // same id, other content
		if weakID(evil) != idZ {
			t.Fatal("the seam does not collide")
		}
		pack := buildPack(
			pobj{typ: typeRefDelta, ref: idX, data: insertDelta(len(x), evil)},
			pobj{typ: typeRefDelta, ref: idZ, data: insertDelta(len(z), []byte("kid"))})
		res, _, err := index(t, pack, st, Limits{})
		if !errors.Is(err, ErrCollision) || res != nil {
			t.Errorf("id(Z) < id(X) is %v: a pack object with the id of a store object and another content: err %v, accepted %v", zFirst, err, res != nil)
		}
	}
}

// R5-5: the pass-two inflate of one entry asks the deadline every scanSlice
// bytes, and a refusal stops it.
func TestR5WholeInflateAsksTheDeadline(t *testing.T) {
	var p packBuilder
	b := p.blob(make([]byte, 8<<20))
	p.ofs(b, tag(1, 16))
	pack := fastPack(p.objs)
	calls := 0
	hooks := &testHooks{alive: func() error { calls++; return nil }}
	res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, detGenLimits(Limits{}), hooks)
	if err != nil || res == nil {
		t.Fatal(err)
	}
	if calls < (8<<20)/scanSlice {
		t.Errorf("the deadline was asked %d times for an 8 MiB inflate, want at least %d", calls, (8<<20)/scanSlice)
	}
	late := errors.New("deadline")
	n := 0
	hooks = &testHooks{alive: func() error {
		if n++; n > 20 {
			return late
		}
		return nil
	}}
	if _, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, detGenLimits(Limits{}), hooks); !errors.Is(err, late) {
		t.Errorf("an inflate that outlasts the deadline: err %v", err)
	}
}

// greedyStore ignores the max it is given.
type greedyStore struct{ mapStore }

func (g greedyStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	return g.mapStore.Read(ctx, id, math.MaxInt32)
}

// R5-6: a store that returns more than it was asked for is refused before the
// bytes are charged or kept.
func TestR5StoreAnswerPastRoomIsRefused(t *testing.T) {
	st := greedyStore{mapStore{}}
	base := pattern(2<<20, 3)
	id := st.add(Blob, base)
	pack := fastPack([]pobj{{typ: typeRefDelta, ref: id, data: growDelta(len(base), []byte("tail"))}})
	var bud *budget
	hooks := &testHooks{budget: func(b *budget) { bud = b }}
	lim := Limits{MaxLiveBytes: 1 << 20, MaxTotalBytes: 1 << 30, MaxQuarantineBytes: 1 << 30, MaxObjectBytes: 64 << 20}
	res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, lim, hooks)
	if !errors.Is(err, ErrLimit) || res != nil {
		t.Fatalf("err %v, accepted %v", err, res != nil)
	}
	if bud.byChan[chStore] != 0 {
		t.Errorf("%d bytes charged for an answer that was refused", bud.byChan[chStore])
	}
}

// R5-7: the pass that rehashes a completed thin pack is charged, and so are the
// bytes the completion writes.
func TestR5CompletionIsCharged(t *testing.T) {
	st := mapStore{}
	var p packBuilder
	p.thin(st, pattern(1<<20, 4), tag(1, 32))
	pack := fastPack(p.objs)
	var bud *budget
	hooks := &testHooks{budget: func(b *budget) { bud = b }}
	res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, detGenLimits(Limits{}), hooks)
	if err != nil || res == nil {
		t.Fatal(err)
	}
	if got := bud.byChan[chHash]; got == 0 || got != res.ix.appendAt {
		t.Errorf("rehash charged %d bytes, the file hashed is %d", got, res.ix.appendAt)
	}
	fi, err := os.Stat(res.PackPath)
	if err != nil {
		t.Fatal(err)
	}
	// The pack file as received was written over by the appended base and the
	// trailer: what was charged is every byte written, the 20-byte received
	// trailer included.
	if bud.disk < fi.Size() {
		t.Errorf("%d bytes charged to the quarantine for a pack file of %d", bud.disk, fi.Size())
	}
}

func TestR5NegativeDeltaBoundIsRefused(t *testing.T) {
	if _, err := ApplyDelta([]byte("abc"), insertDelta(3, []byte("abcd")), -1); !errors.Is(err, ErrLimit) {
		t.Errorf("a negative bound: err %v", err)
	}
}

func TestR5ValidateMaxObjectsFitsInt32Entries(t *testing.T) {
	if err := (Limits{MaxObjects: math.MaxInt32 / 2}).Validate(); err != nil {
		t.Errorf("MaxInt32/2: %v", err)
	}
	if err := (Limits{MaxObjects: math.MaxInt32/2 + 1}).Validate(); err == nil {
		t.Errorf("MaxInt32/2+1 objects accepted: entries are int32 and a thin pack doubles the count")
	}
}

type r5ZeroSrc struct{ n *int64 }

func (z r5ZeroSrc) Read(p []byte) (int, error) {
	clear(p)
	*z.n += int64(len(p))
	return len(p), nil
}

// R5-1b: once the quarantine refuses a chunk the stream reads no further.
func TestR5StreamStopsReadingAfterQuarantineRefusal(t *testing.T) {
	var consumed int64
	s := newStream(r5ZeroSrc{&consumed}, io.Discard, sha1.New(), 64<<20)
	s.charge = func(int64) error { return limitErr("quarantine full") }
	_, err := io.Copy(io.Discard, s)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err %v", err)
	}
	if consumed > 1<<20 {
		t.Errorf("%d bytes read from the source after the quarantine refused", consumed)
	}
}

type r5AskedStore struct {
	mapStore
	called bool
}

func (s *r5AskedStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	s.called = true
	return s.mapStore.Read(ctx, id, max)
}

// R5-6b: a budget with no byte left is not given to the store as a negative bound.
func TestR5ReadStoreWithNoRoomDoesNotAskTheStore(t *testing.T) {
	st := &r5AskedStore{mapStore: mapStore{}}
	id := st.add(Blob, []byte("x"))
	b := &budget{maxLive: 100, maxInfl: 1 << 20, live: 200}
	ix := &indexer{ctx: context.Background(), lim: Limits{MaxObjectBytes: 1 << 20}, st: st, b: b}
	if _, _, err := ix.readStore(id); !errors.Is(err, ErrLimit) {
		t.Fatalf("err %v", err)
	}
	if st.called {
		t.Errorf("the store was asked with no room left")
	}
}

// A growTo that already has the room neither reallocates nor charges.
func TestR5GrowToWithRoomIsFree(t *testing.T) {
	b := newBudget(Limits{}.withDefaults())
	s := make([]int32, 3, 100)
	got, err := growTo(b, s, 50)
	if err != nil || cap(got) != 100 || b.live != 0 {
		t.Errorf("cap %d, live %d, err %v", cap(got), b.live, err)
	}
}

type r5FailSrc struct{}

func (r5FailSrc) Read([]byte) (int, error) { return 0, errors.New("boom") }

// A source that fails is reported by Read, not read as an empty answer.
func TestR5StreamReadReportsASourceError(t *testing.T) {
	s := newStream(r5FailSrc{}, io.Discard, sha1.New(), 1<<20)
	if n, err := s.Read(make([]byte, 8)); err == nil {
		t.Errorf("Read returned %d, nil after the source failed", n)
	}
}

// One refusal of the deadline, asked once, reaches the caller of the inflate.
func TestR5AliveReaderReportsOneRefusal(t *testing.T) {
	late := errors.New("deadline")
	asked := 0
	a := &aliveReader{r: bytes.NewReader(make([]byte, 4*scanSlice)), alive: func() error {
		if asked++; asked == 2 {
			return late
		}
		return nil
	}}
	if _, err := io.Copy(io.Discard, a); !errors.Is(err, late) {
		t.Errorf("err %v", err)
	}
}

// A delta result for an entry the store does not hold is not compared, and the
// store is not read.
func TestR5CompareEntryWithoutStoreCopyReadsNothing(t *testing.T) {
	st := &r5AskedStore{mapStore: mapStore{}}
	ix := &indexer{ctx: context.Background(), lim: DefaultLimits, st: st, b: newBudget(DefaultLimits)}
	ix.ents = make([]entry, 1)
	if err := ix.compareEntry(0, Blob, []byte("x")); err != nil || st.called {
		t.Errorf("err %v, store read %v", err, st.called)
	}
}

// A store with no such object is not read to find a collision.
func TestR5CollisionAtMissingObjectReadsNothing(t *testing.T) {
	st := &r5AskedStore{mapStore: mapStore{}}
	ix := &indexer{ctx: context.Background(), lim: DefaultLimits, st: st, b: newBudget(DefaultLimits)}
	ix.ents = make([]entry, 1)
	if err := ix.collisionAt(0, Blob, []byte("x")); err != nil || st.called {
		t.Errorf("err %v, store read %v", err, st.called)
	}
}
