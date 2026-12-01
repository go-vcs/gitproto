package packfile

// Untracked repro of the re-review of go-vcs/gitproto#22 at ed6e893. The idx
// room of the automatic quarantine cap is smaller than at de6805b but is still
// one counter with the pack: thin bases spend it. The committed repro sets
// MaxPackBytes to the pack's own length, where the room is a few hundred
// bytes; at MaxPackBytes = 1 MiB the room is 28/9 of twice MaxPackBytes.

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"testing"
)

func TestR22bIdxRoomStillSpentOnThinBases(t *testing.T) {
	for _, nBases := range []int{3, 5, 7} {
		rng := rand.New(rand.NewSource(int64(nBases)))
		st := mapStore{}
		var p packBuilder
		for i := 0; i < nBases; i++ {
			base := make([]byte, 1<<20) // incompressible
			rng.Read(base)
			p.thin(st, base, []byte{byte('a' + i)})
		}
		// 96 KiB of received bytes so that the work and memory budgets, which
		// grow with what is received, are not what refuses the bases.
		pad := make([]byte, 96<<10)
		rng.Read(pad)
		p.blob(pad)
		pack := fastPack(p.objs)
		dir := t.TempDir()
		lim := Limits{MaxPackBytes: 1 << 20}
		res, err := Index(context.Background(), bytes.NewReader(pack), dir, st, lim)
		if err != nil {
			if !errors.Is(err, ErrLimit) {
				t.Fatalf("%d bases: neither accepted nor refused by a limit: %v", nBases, err)
			}
			t.Logf("%d bases: refused (%v)", nBases, err)
			continue
		}
		total := r22DirSize(t, dir)
		bound := 2*lim.MaxPackBytes + idxFileSize(int64(res.Objects), 0)
		t.Logf("%d bases: pack of %d bytes, MaxPackBytes %d, quarantine holds %d bytes (%.1f times MaxPackBytes), automatic cap %d",
			nBases, len(pack), lim.MaxPackBytes, total, float64(total)/float64(lim.MaxPackBytes), lim.withDefaults().MaxQuarantineBytes)
		if total > bound {
			t.Errorf("%d bases: the quarantine holds %d bytes; twice MaxPackBytes plus its idx is %d", nBases, total, bound)
		}
	}
}

// The idx has a counter of its own under an automatic quarantine limit: filling
// it leaves the pack file's room whole, and the pack file's room cannot be
// spent on the idx. A limit the caller set is one counter for both.
func TestR22bIdxCounterIsSeparate(t *testing.T) {
	b := newBudget(Limits{MaxPackBytes: 100}.withDefaults())
	room := b.maxIdx
	if room <= 0 || b.maxDisk != 200 {
		t.Fatalf("idx room %d, pack file room %d", room, b.maxDisk)
	}
	if err := b.chargeIdx(room); err != nil {
		t.Fatalf("the idx room itself: %v", err)
	}
	if err := b.chargeIdx(1); !errors.Is(err, ErrLimit) {
		t.Errorf("one byte over the idx room: %v", err)
	}
	if err := b.chargeDisk(200); err != nil {
		t.Errorf("the pack file's room after the idx's was spent: %v", err)
	}
	if err := b.chargeDisk(1); !errors.Is(err, ErrLimit) {
		t.Errorf("one byte over the pack file's room: %v", err)
	}
	c := newBudget(Limits{MaxQuarantineBytes: 10}.withDefaults())
	if err := c.chargeDisk(6); err != nil {
		t.Fatal(err)
	}
	if err := c.chargeIdx(5); !errors.Is(err, ErrLimit) {
		t.Errorf("the caller's single limit: 6 + 5 of 10: %v", err)
	}
	if err := c.chargeIdx(4); err != nil {
		t.Errorf("the caller's single limit: 6 + 4 of 10: %v", err)
	}
}

// Over the combinations of MaxPackBytes and MaxObjects, the pack file (received
// bytes and appended thin bases) is bounded by twice MaxPackBytes on a counter of
// its own, as at v0.5.0, and the total cap is that plus the idx room, which is
// the idx of at most min(2*MaxObjects, 2*MaxPackBytes/9) objects.
func TestR22bCapRatioTable(t *testing.T) {
	for _, mp := range []int64{1, 9, 100, 1 << 10, 1 << 20, 16 << 20, 18 << 20, 64 << 20, 1 << 30, 2 << 30, 1 << 40, 1<<63 - 1} {
		for _, mo := range []int{1, 1000, 2_000_000, 1<<30 - 1} {
			l := Limits{MaxPackBytes: mp, MaxObjects: mo}.withDefaults()
			c := l.MaxQuarantineBytes
			if c < 0 {
				t.Errorf("MaxPackBytes %d MaxObjects %d: negative cap %d", mp, mo, c)
			}
			b := newBudget(l)
			if b.maxDisk != mulSat(mp, 2) {
				t.Errorf("MaxPackBytes %d MaxObjects %d: the pack file's counter is %d, want twice MaxPackBytes", mp, mo, b.maxDisk)
			}
			n := min(2*int64(mo), mulSat(mp, 2)/9)
			if want := satAdd(mulSat(mp, 2), idxFileSize(n, n)); c > want || b.maxIdx > idxFileSize(n, n) {
				t.Errorf("MaxPackBytes %d MaxObjects %d: cap %d, idx room %d; the idx of %d objects is at most %d", mp, mo, c, b.maxIdx, n, idxFileSize(n, n))
			}
			if c != satAdd(b.maxDisk, b.maxIdx) {
				t.Errorf("MaxPackBytes %d MaxObjects %d: cap %d is not the pack file's counter %d plus the idx room %d", mp, mo, c, b.maxDisk, b.maxIdx)
			}
		}
	}
}
