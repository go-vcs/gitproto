package odb

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// seams are the moments of a lookup at which these tests repack.
var seams = []struct {
	name string
	at   *func()
}{
	{"once objects/pack is listed", &afterList},
	{"before the pack is opened", &beforeLoad},
	{"between the scan and the lookup", &afterRescan},
}

// lookups are the three calls that can declare an object absent. Each says
// whether it found the object.
var lookups = []struct {
	name string
	call func(*Store, context.Context, packfile.ID) (bool, error)
}{
	{"Read", func(s *Store, ctx context.Context, id packfile.ID) (bool, error) {
		_, _, err := s.Read(ctx, id, 1<<10)
		return err == nil, err
	}},
	{"Type", func(s *Store, ctx context.Context, id packfile.ID) (bool, error) {
		_, ok, err := s.Type(ctx, id)
		return ok, err
	}},
	{"Locate", func(s *Store, ctx context.Context, id packfile.ID) (bool, error) {
		_, err := s.Locate(ctx, id)
		return err == nil, err
	}},
}

func hook(t *testing.T, at *func(), f func()) {
	t.Helper()
	old := *at
	*at = f
	t.Cleanup(func() { *at = old })
}

func removePack(t *testing.T, base string) {
	t.Helper()
	for _, ext := range []string{".idx", ".pack"} {
		if err := os.Remove(base + ext); err != nil {
			t.Fatal(err)
		}
	}
}

// repacker installs p and returns a function that does what a repack does: the
// same objects in a new pack, then the old pack deleted.
func repacker(t *testing.T, dir string, p *pb) func() {
	t.Helper()
	p.install(t, dir)
	cur := lastPack
	return func() {
		p.install(t, dir)
		old := cur
		cur = lastPack
		removePack(t, old)
	}
}

// absent reports whether a lookup's answer is that the object does not exist.
func absent(ok bool, err error) bool {
	return !ok && (err == nil || errors.Is(err, packfile.ErrNotFound))
}

func TestLookupSurvivesRepacks(t *testing.T) {
	for _, seam := range seams {
		for _, l := range lookups {
			for _, moves := range []int{1, maxMoves} {
				t.Run(l.name+"/"+seam.name+"/"+itoa(moves), func(t *testing.T) {
					dir := newObjects(t)
					s := mustOpen(t, dir, Limits{})
					p, id := blobPack("moved by each repack")
					repack := repacker(t, dir, p)
					n := 0
					hook(t, seam.at, func() {
						if n < moves {
							n++
							repack()
						}
					})
					if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
						t.Fatalf("after %d repacks: found %v, %v", n, ok, err)
					}
					if n != moves {
						t.Fatalf("%d repacks, want %d", n, moves)
					}
				})
			}
		}
	}
}

func TestLookupGivesUpWithoutSayingAbsent(t *testing.T) {
	for _, seam := range seams {
		for _, l := range lookups {
			t.Run(l.name+"/"+seam.name, func(t *testing.T) {
				dir := newObjects(t)
				s := mustOpen(t, dir, Limits{})
				p, id := blobPack("never still")
				repack := repacker(t, dir, p)
				n := 0
				hook(t, seam.at, func() {
					// Far above the bound, so that a lookup without one fails here
					// instead of running for ever.
					if n++; n > 4*maxMoves {
						t.Fatal("the lookup does not stop")
					}
					repack()
				})
				ok, err := l.call(s, context.Background(), id)
				if ok || err == nil || errors.Is(err, packfile.ErrNotFound) || !strings.Contains(err.Error(), "objects/pack kept changing") {
					t.Fatalf("found %v, %v", ok, err)
				}
				if n != maxMoves+1 {
					t.Fatalf("%d scans, want %d", n, maxMoves+1)
				}
			})
		}
	}
}

// An object whose only pack is deleted is absent: the next listing settles it.
func TestLookupOfADeletedObjectIsAbsent(t *testing.T) {
	for _, seam := range seams {
		for _, l := range lookups {
			t.Run(l.name+"/"+seam.name, func(t *testing.T) {
				dir := newObjects(t)
				s := mustOpen(t, dir, Limits{})
				p, id := blobPack("deleted for good")
				p.install(t, dir)
				gone := false
				hook(t, seam.at, func() {
					if !gone {
						gone = true
						removePack(t, lastPack)
					}
				})
				if ok, err := l.call(s, context.Background(), id); !absent(ok, err) || !gone {
					t.Fatalf("found %v, %v (pack deleted: %v)", ok, err, gone)
				}
			})
		}
	}
}

// The base of a REF_DELTA can be in another pack, and that one can be repacked.
func TestDeltaBaseSurvivesARepack(t *testing.T) {
	for _, l := range lookups[:2] { // Locate does not follow bases
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			bp, base := blobPack("the base")
			want := []byte("the base, and more")
			dp := newPB()
			dp.ref(packfile.Blob, base, len("the base"), want)
			dp.install(t, dir)
			s := mustOpen(t, dir, Limits{})
			repack := repacker(t, dir, bp)
			n := 0
			hook(t, &afterRescan, func() {
				if n++; n == 1 {
					repack()
				}
			})
			if ok, err := l.call(s, context.Background(), oid(packfile.Blob, want)); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}

func TestMovingLookupStopsWithItsContext(t *testing.T) {
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("cancelled meanwhile")
			repack := repacker(t, dir, p)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hook(t, &afterRescan, func() {
				repack()
				cancel()
			})
			if ok, err := l.call(s, ctx, id); ok || !errors.Is(err, context.Canceled) {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}

// Files that stay as they are, and never load, are not a directory that moves: an
// object the store does not hold is absent beside them.
func TestStillLeftoversDoNotHideAnAbsence(t *testing.T) {
	_, id := blobPack("held by nothing")
	for _, l := range lookups {
		t.Run(l.name+"/a lone idx", func(t *testing.T) {
			dir := newObjects(t)
			p, _ := blobPack("its pack is gone")
			p.install(t, dir)
			if err := os.Remove(lastPack + ".pack"); err != nil {
				t.Fatal(err)
			}
			s := mustOpen(t, dir, Limits{})
			if ok, err := l.call(s, context.Background(), id); !absent(ok, err) {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}

// The .pack alone goes between the scan's look at it and its opening, so the idx is
// still there when the opening fails.
func TestLookupSurvivesAPackDeletedFirst(t *testing.T) {
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("its pack goes first")
			p.install(t, dir)
			old, n := lastPack, 0
			hook(t, &beforeLoad, func() {
				if n++; n == 1 {
					p.install(t, dir)
					if err := os.Remove(old + ".pack"); err != nil {
						t.Fatal(err)
					}
				}
			})
			if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}

// The idx of a listed pack is deleted first, as git does, while its .pack is still
// there.
func TestLookupSurvivesAnIdxDeletedFirst(t *testing.T) {
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("its idx goes first")
			p.install(t, dir)
			old, n := lastPack, 0
			hook(t, &afterList, func() {
				if n++; n == 1 {
					p.install(t, dir)
					if err := os.Remove(old + ".idx"); err != nil {
						t.Fatal(err)
					}
				}
			})
			if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}

// A listed idx has no pack at the scan's first look and has one at the next.
func TestLookupSurvivesAPackThatComesBack(t *testing.T) {
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("away for a moment")
			p.install(t, dir)
			pack, n := lastPack+".pack", 0
			if err := os.Rename(pack, pack+".away"); err != nil {
				t.Fatal(err)
			}
			hook(t, &afterNoPack, func() {
				if n++; n == 1 {
					if err := os.Rename(pack+".away", pack); err != nil {
						t.Fatal(err)
					}
				}
			})
			if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}
