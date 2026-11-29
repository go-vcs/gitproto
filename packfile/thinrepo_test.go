package packfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// thinRepoPack is a push into a NON-EMPTY repository: the store holds n bases
// of one MiB each (plus unrelated objects), and the pack is a handful of bytes
// per base, every delta a REF_DELTA on a base only the store has.
func thinRepoPack(n int) ([]byte, Store, int64) {
	st := mapStore{}
	for i := 0; i < 50; i++ { // what the repository holds besides
		st.add(Blob, tag(i, 100))
	}
	var p packBuilder
	var held int64
	for i := 0; i < n; i++ {
		base := pattern(1<<20, i+1)
		p.thin(st, base, []byte{byte('a' + i)})
		held += int64(len(base)) + 1
	}
	return fastPack(p.objs), st, held
}

// A tiny push whose thin bases are large is charged for them: the bases are
// resolved from the repository, and each one is read, held and appended. The
// accepted push is held to the bound, the refused one returns an error and no
// result, and nothing of the repository's growth is left uncharged.
func TestThinPacksIntoANonEmptyRepositoryAreCharged(t *testing.T) {
	pack, st, held := thinRepoPack(8)
	if int64(len(pack)) > held/1000 {
		t.Fatalf("the push is %d bytes for %d bytes of bases: not a thin pack", len(pack), held)
	}
	// ACCEPTED, with a budget that holds what the bases come to.
	// Each base is read (held bytes in all) and each delta applied (as many).
	lim := Limits{MaxTotalBytes: 2*held + 1<<20, MaxLiveBytes: 16 << 20}
	res, dir, err := index(t, pack, st, lim)
	if err != nil || res == nil {
		t.Fatalf("the accepted push: %v", err)
	}
	var grown int64
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if fi, err := os.Stat(filepath.Join(dir, e.Name())); err == nil {
			grown += fi.Size()
		}
	}
	if grown > int64(len(pack))+lim.MaxTotalBytes {
		t.Errorf("the quarantine holds %d bytes, past the pack (%d) and the charged total (%d)", grown, len(pack), lim.MaxTotalBytes)
	}
	// REFUSED: the same push with a total that the bases overrun by one object.
	// A base read from the repository and not charged to it would pass.
	for _, total := range []int64{held / 2, held * 3 / 2} {
		res, _, err := index(t, pack, st, Limits{MaxTotalBytes: total, MaxLiveBytes: 16 << 20})
		if !errors.Is(err, ErrLimit) || res != nil {
			t.Errorf("MaxTotalBytes %d for %d bytes of thin bases: err %v, result %v", total, held, err, res != nil)
		}
	}
	// The live bound too: each base is held while its deltas are applied.
	res, _, err = index(t, pack, st, Limits{MaxTotalBytes: held * 4, MaxLiveBytes: 1 << 20})
	if !errors.Is(err, ErrLimit) || res != nil {
		t.Errorf("MaxLiveBytes 1 MiB for 1 MiB bases: err %v, result %v", err, res != nil)
	}
}

// The detector's measure over the same push: accepted, and what the process
// holds stays within what the budget charged.
func TestThinRepositoryPushIsWithinTheChargedBound(t *testing.T) {
	pack, st, held := thinRepoPack(8)
	gen := detRun(t, pack, st, detGenLimits(Limits{}), false)
	if gen.err != nil {
		t.Fatalf("the push is refused: %v", gen.err)
	}
	lim := Limits{MaxLiveBytes: gen.b.peakLive, MaxTotalBytes: gen.b.inflated, MaxQuarantineBytes: 1 << 30}
	if gen.b.inflated < 2*held {
		t.Fatalf("charged %d bytes for %d bytes of bases read and as many applied", gen.b.inflated, held)
	}
	m := detRun(t, pack, st, lim, true)
	if m.err != nil {
		t.Fatalf("limits equal to what the push charged refuse it: %v", m.err)
	}
	detCheck(t, "thin pushes into a repository of 50 objects and 8 MiB of bases", m, lim)
}
