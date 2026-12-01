package packfile

// Findings of the security review of pull request #22 (head de6805b), kept as
// tests: each asserts the CORRECT behaviour.

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"os"
	"testing"
)

func r22DirSize(t *testing.T, dir string) (total int64) {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		fi, err := de.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += fi.Size()
	}
	return total
}

// R22-1 (MUST). The room the automatic quarantine cap adds for the idx
// (idx.go:141-149: the idx of 2*MaxObjects objects, 112 MiB at the default
// MaxObjects) is not reserved for the idx: thin bases spend it. A deployment
// that bounds a push with MaxPackBytes alone had "at most twice MaxPackBytes"
// on disk (v0.5.0, types.go:126-127); a thin pack of a few hundred bytes now
// writes megabytes of bases there. What the quarantine holds must stay within
// twice MaxPackBytes plus the idx that was really written.
func TestR22IdxRoomIsNotSpentOnThinBases(t *testing.T) {
	rng := rand.New(rand.NewSource(22))
	st := mapStore{}
	var p packBuilder
	for i := 0; i < 2; i++ {
		base := make([]byte, 1<<20) // incompressible: written as large as it is
		rng.Read(base)
		p.thin(st, base, []byte{byte('a' + i)})
	}
	pack := fastPack(p.objs)
	dir := t.TempDir()
	lim := Limits{MaxPackBytes: int64(len(pack))}
	res, err := Index(context.Background(), bytes.NewReader(pack), dir, st, lim)
	if err != nil {
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("neither accepted nor refused by a limit: %v", err)
		}
		return // refused: the bound held
	}
	total := r22DirSize(t, dir)
	bound := 2*lim.MaxPackBytes + idxSize(int64(res.Objects), 0) // no large offset: the file's size
	t.Logf("pack of %d bytes = MaxPackBytes; quarantine holds %d bytes (%.0f times MaxPackBytes); automatic cap %d",
		len(pack), total, float64(total)/float64(len(pack)), lim.withDefaults().MaxQuarantineBytes)
	if total > bound {
		t.Errorf("the quarantine holds %d bytes; twice MaxPackBytes plus its idx is %d", total, bound)
	}
}

// r22Yes holds every object, as a commit.
type r22Yes struct{ typ Type }

func (s r22Yes) Type(context.Context, ID) (Type, bool, error) { return s.typ, true, nil }
func (r22Yes) Read(context.Context, ID, int) (Type, []byte, error) {
	return 0, nil, ErrNotFound
}

// R22-2 (SHOULD). A push that creates many refs on objects the store already
// holds (a mirror push: a tiny pack, 100 000 tips) was accepted at v0.5.0 (48
// bytes per tip, 4.8 MiB under the 8 MiB floor) and is refused now (112 bytes
// per kept answer, 11.2 MiB): connectivity.go:184.
func TestR22ManyTipsOnStoreObjectsAreStillAccepted(t *testing.T) {
	res := mustIndex(t, fastPack([]pobj{{typ: 3, data: []byte("x")}}), nil, Limits{})
	tips := make([]Tip, 100_000)
	for i := range tips {
		tips[i].ID[0], tips[i].ID[1], tips[i].ID[2], tips[i].ID[19] = byte(i>>16), byte(i>>8), byte(i), 1
		tips[i].Want = Commit
	}
	var charge int64
	res.ix.b.watch = func(_, n int64) { charge += n }
	defer func() { res.ix.b.watch = nil }()
	if err := CheckConnectivity(context.Background(), res, r22Yes{Commit}, tips); err != nil {
		t.Errorf("100000 refs on objects of the store: %v", err)
	}
	if charge != 0 {
		t.Errorf("the tips' answers were charged %d bytes: they are not kept", charge)
	}
}

// R22-3 (SHOULD, not new). A store answer that is not one of the four types is
// kept as "present" and accepted for a tip or link that requires no type
// (connectivity.go:181-189, :199).
func TestR22StoreAnswerOfNoTypeIsNotPresent(t *testing.T) {
	res := mustIndex(t, fastPack([]pobj{{typ: 3, data: []byte("x")}}), nil, Limits{})
	for _, typ := range []Type{0, 5, 9} {
		if err := CheckConnectivity(context.Background(), res, r22Yes{typ}, []Tip{{ID: ID{7}}}); !errors.Is(err, ErrCorrupt) {
			t.Errorf("a tip the store calls a %s: %v, want ErrCorrupt", typ, err)
		}
	}
	for _, typ := range []Type{Commit, Tree, Blob, Tag} {
		if err := CheckConnectivity(context.Background(), res, r22Yes{typ}, []Tip{{ID: ID{7}}}); err != nil {
			t.Errorf("a tip the store calls a %s: %v", typ, err)
		}
	}
	// The same answer for a link target of the pack.
	tree := tent("100644", "f", ID{8})
	res = mustIndex(t, buildPack(pobj{typ: 2, data: tree}), nil, Limits{})
	if err := CheckConnectivity(context.Background(), res, r22Yes{5}, nil); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a link target the store calls type 5: %v, want ErrCorrupt", err)
	}
}
