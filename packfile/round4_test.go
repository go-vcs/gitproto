package packfile

// Round 4 of the security review of the pack indexer: budgets that scale with
// the bytes received, deadlines that are checked after the last step, a blocking
// reader, a Walk that fails, a thin duplicate that does not depend on the order
// of the ids, and ids that cluster.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"
)

// thinPush builds a push of k deltas of a few bytes each, every one against a
// base of baseSize bytes that the repository holds.
func thinPush(k, baseSize int) ([]byte, Store) {
	st := mapStore{}
	for i := 0; i < 20; i++ {
		st.add(Blob, tag(i, 300))
	}
	rng := rand.New(rand.NewSource(99))
	var objs []pobj
	for i := 0; i < k; i++ {
		big := make([]byte, baseSize)
		rng.Read(big)
		id := st.add(Blob, big)
		d := append(append(varint(uint64(len(big))), varint(10)...), append(copyOp(7, 9), 1, byte('0'+i))...)
		objs = append(objs, pobj{typ: typeRefDelta, ref: id, data: d})
	}
	return fastPack(objs), st
}

// Round 4, item 1: a push of 158 bytes on a non-empty store wrote 75.5 MB (x477,869
// of what was received) at the DEFAULT limits. The budgets of a limit left at
// zero are autoFloor plus K times the bytes received.
func TestSmallThinPushIsBoundedAtTheDefaults(t *testing.T) {
	pack, st := thinPush(3, 24<<20)
	if len(pack) > 400 {
		t.Fatalf("the push is %d bytes, not a few hundred", len(pack))
	}
	dir := t.TempDir()
	var bud *budget
	res, err := indexWith(context.Background(), bytes.NewReader(pack), dir, st, Limits{}, &testHooks{budget: func(b *budget) { bud = b }})
	if !errors.Is(err, ErrLimit) || res != nil {
		t.Fatalf("%d bytes naming 72 MiB of bases, at the defaults: err %v, result %v", len(pack), err, res != nil)
	}
	if bud.disk > autoFloor+int64(len(pack))*(1+autoDiskK) || bud.inflated > autoFloor+int64(len(pack))*autoTotalK {
		t.Errorf("charged %d disk and %d inflated for a push of %d bytes", bud.disk, bud.inflated, len(pack))
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("%d files left in the quarantine", len(ents))
	}

	// A base within the floor is served at the defaults, and what the
	// quarantine grows by is within the bound of the received bytes.
	pack, st = thinPush(2, 1<<20)
	res, err = Index(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{})
	if err != nil {
		t.Fatalf("two 1 MiB bases named by %d bytes, at the defaults: %v", len(pack), err)
	}
	fi, serr := os.Stat(res.PackPath)
	if serr != nil {
		t.Fatal(serr)
	}
	if bound := autoFloor + int64(len(pack))*(1+autoDiskK); fi.Size() > bound {
		t.Errorf("quarantine pack %d bytes, bound %d for %d received", fi.Size(), bound, len(pack))
	}
}

// Round 4, item 4: an answer that arrives after the deadline is an error, also
// when the deadline passed in the last step (the rename into the quarantine),
// and nothing is left behind.
func TestAnswerAfterTheDeadlineIsAnError(t *testing.T) {
	old := rename
	defer func() { rename = old }()
	rename = func(a, b string) error { time.Sleep(600 * time.Millisecond); return old(a, b) }
	pack := buildPack(pobj{typ: 3, data: []byte("late finish")})
	dir := t.TempDir()
	res, err := Index(context.Background(), bytes.NewReader(pack), dir, nil, Limits{Timeout: 200 * time.Millisecond})
	if err == nil || res != nil {
		t.Fatalf("accepted after the deadline: err %v, result %v", err, res != nil)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("%d files left behind", len(ents))
	}
}

// Round 4, item 7: a Walk whose fn fails gives back what it charged.
func TestWalkThatFailsGivesTheBudgetBack(t *testing.T) {
	var p packBuilder
	b := p.blob(pattern(2<<20, 3))
	for k := 0; k < 6; k++ {
		p.ofs(b, tag(k, 32))
	}
	p.blob(pattern(1<<20, 9))
	pack := fastPack(p.objs)
	gen := detRun(t, pack, nil, detGenLimits(Limits{}), false)
	if gen.err != nil {
		t.Fatal(gen.err)
	}
	var bud *budget
	lim := Limits{MaxLiveBytes: gen.b.peakLive, MaxTotalBytes: 100 * gen.b.inflated}
	res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim, &testHooks{budget: func(b *budget) { bud = b }})
	if err != nil {
		t.Fatal(err)
	}
	live0 := bud.live
	boom := errors.New("consumer error")
	n := 0
	if werr := res.Walk(context.Background(), func(ID, Type, []byte) error {
		if n++; n == 3 {
			return boom
		}
		return nil
	}); !errors.Is(werr, boom) {
		t.Fatalf("the Walk: %v", werr)
	}
	if bud.live != live0 {
		t.Errorf("live bytes %d after a failed Walk, %d before: %d leaked", bud.live, live0, bud.live-live0)
	}
	if werr := res.Walk(context.Background(), func(ID, Type, []byte) error { return nil }); werr != nil {
		t.Errorf("the next, complete Walk: %v", werr)
	}
}

// Round 4, item 6: an object that the pack holds twice, once as a delta and once
// as the thin base another delta names, is accepted whatever the order of the
// two ids (it was refused when idZ < idX): git's index-pack has no uniqueness
// check either.
func TestThinDuplicateDoesNotDependOnIDOrder(t *testing.T) {
	for _, zFirst := range []bool{false, true} {
		st := mapStore{}
		x := bytes.Repeat([]byte("r4"), 40)
		idX := st.add(Blob, x)
		var z []byte
		var idZ ID
		for i := 0; ; i++ {
			z = append(append([]byte(nil), x...), fmt.Sprint("+", i)...)
			idZ = blobID(z)
			if (bytes.Compare(idZ[:], idX[:]) < 0) == zFirst {
				break
			}
		}
		st.add(Blob, z)
		d := append(append([]byte(nil), z...), "?"...)
		pack := buildPack(pobj{typ: typeRefDelta, ref: idX, data: insertDelta(len(x), z)},
			pobj{typ: typeRefDelta, ref: idZ, data: insertDelta(len(z), d)})
		res, _, err := index(t, pack, st, Limits{})
		if err != nil || res == nil {
			t.Errorf("id(Z) < id(X) is %v: %v", zFirst, err)
		}
	}
}

// Round 4: ids that cluster (sequential in their low or high bytes, one bit
// apart) do not make the id table linear-probe.
func TestIDTableClusters(t *testing.T) {
	const n = 100_000
	for name, mk := range map[string]func(i int, id *ID){
		"sequential-low":  func(i int, id *ID) { id[16], id[17], id[18], id[19] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i) },
		"sequential-high": func(i int, id *ID) { id[0], id[1], id[2], id[3] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i) },
		"one-bit": func(i int, id *ID) {
			id[i%20] ^= 1 << (i % 8)
			id[(i/160)%20] ^= byte(i / 160)
			id[10], id[11] = byte(i>>8), byte(i)
		},
	} {
		ents := make([]entry, n)
		for i := range ents {
			mk(i, &ents[i].id)
		}
		b := newBudget(Limits{}.withDefaults())
		var tab idTable
		for i := range ents {
			if _, err := tab.put(b, ents, int32(i)); err != nil {
				t.Fatal(err)
			}
		}
		if tab.probes > 32*n {
			t.Errorf("%s: %d probes for %d ids", name, tab.probes, n)
		}
	}
}
