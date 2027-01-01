package odb

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// hookReadDir makes f answer the n-th read of a listing of objects/pack, counted from
// 1, and the real one where f says it does not.
func hookReadDir(t *testing.T, f func(n int) bool) *int {
	t.Helper()
	old, n := readDir, 0
	readDir = func(d *os.File, max int) ([]fs.DirEntry, error) {
		if n++; f(n) {
			return nil, io.EOF
		}
		return old(d, max)
	}
	t.Cleanup(func() { readDir = old })
	return &n
}

// age makes objects/pack look unchanged for an hour.
func age(t *testing.T, dir string) {
	t.Helper()
	stamp(t, dir, time.Now().Add(-time.Hour))
}

// unsettle gives objects/pack an mtime that is ahead of the clock. However slow the
// test is, the directory is then neither settled nor changed within a tick.
func unsettle(t *testing.T, dir string) {
	t.Helper()
	stamp(t, dir, time.Now().Add(time.Hour))
}

func stamp(t *testing.T, dir string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(dir, "pack"), at, at); err != nil {
		t.Fatal(err)
	}
}

// packStat is the stat of objects/pack.
func packStat(t *testing.T, dir string) fs.FileInfo {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// unseen runs f and puts the mtime of objects/pack back.
func unseen(t *testing.T, dir string, f func()) {
	t.Helper()
	before := packStat(t, dir)
	f()
	stamp(t, dir, before.ModTime())
	if !sameStat(before, packStat(t, dir)) {
		t.Skip("this file system shows the repack in the stat")
	}
}

func setTick(t *testing.T, d time.Duration) {
	t.Helper()
	old := mtimeTick
	mtimeTick = d
	t.Cleanup(func() { mtimeTick = old })
}

// A listing takes several reads. A repack between two of them puts the new pack where
// the listing has been, and deletes the old one before the listing comes to it.
func TestLookupSurvivesARepackDuringTheListing(t *testing.T) {
	for _, settled := range []bool{false, true} {
		for _, l := range lookups {
			name := l.name + "/recent directory"
			if settled {
				name = l.name + "/settled directory"
			}
			t.Run(name, func(t *testing.T) {
				dir := newObjects(t)
				s := mustOpen(t, dir, Limits{})
				p, id := blobPack("listed by neither read")
				repack := repacker(t, dir, p)
				if settled {
					age(t, dir)
				}
				hookReadDir(t, func(n int) bool {
					if n == 1 {
						repack()
					}
					return n == 1
				})
				if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
					t.Fatalf("found %v, %v", ok, err)
				}
			})
		}
	}
}

// On a file system with coarse times a repack can leave the stat as it was before the
// listing. The second listing tells, and the stat after it tells of a repack during
// that one.
func TestLookupSurvivesARepackTheStatDoesNotShow(t *testing.T) {
	for _, both := range []bool{false, true} {
		for _, l := range lookups {
			name := l.name + "/first listing"
			if both {
				name = l.name + "/both listings"
			}
			t.Run(name, func(t *testing.T) {
				dir := newObjects(t)
				s := mustOpen(t, dir, Limits{})
				p, id := blobPack("moved and not seen")
				repack := repacker(t, dir, p)
				unsettle(t, dir)
				hookReadDir(t, func(n int) bool {
					switch {
					case n == 1:
						unseen(t, dir, repack)
						return true
					case n == 2 && both:
						repack()
						return true
					}
					return false
				})
				if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
					t.Fatalf("found %v, %v", ok, err)
				}
			})
		}
	}
}

// The mtime of a directory moves by a timer tick on Linux. However many repacks end
// within one, and whenever they do, no listing and no stat shows them.
func TestLookupSurvivesRepacksWithinATick(t *testing.T) {
	setTick(t, 300*time.Millisecond)
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("moved within a tick")
			repack := repacker(t, dir, p)
			hidden := 0
			hookReadDir(t, func(int) bool {
				if time.Since(packStat(t, dir).ModTime()) >= mtimeTick {
					return false
				}
				hidden++
				unseen(t, dir, repack)
				return true
			})
			// Open's scan is not hooked: the directory is recent for the next one.
			stamp(t, dir, time.Now())
			if err := s.rescan(context.Background(), forceScan); err != nil {
				t.Fatal(err)
			}
			if hidden == 0 {
				t.Skip("too slow: the tick was over before the scan")
			}
			if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
		})
	}
}

// The wait for the tick to end stops with the context.
func TestWaitForTheTickStopsWithItsContext(t *testing.T) {
	setTick(t, time.Minute)
	_, id := blobPack("never written")
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			s := mustOpen(t, newObjects(t), Limits{})
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			start := time.Now()
			if _, err := l.call(s, ctx, id); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v", err)
			}
			if d := time.Since(start); d > mtimeTick/2 {
				t.Fatalf("returned after %v", d)
			}
		})
	}
}

// A scan that is cancelled in its second listing says so.
func TestCancelledInTheSecondListing(t *testing.T) {
	for _, lone := range []bool{false, true} {
		name := "after the listing"
		if lone {
			name = "for a lone idx"
		}
		t.Run(name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, _ := blobPack("beside it")
			p.install(t, dir)
			at := 3 // two reads make a listing: the entries, then the end
			if lone {
				at = 5
				if err := os.Remove(lastPack + ".pack"); err != nil {
					t.Fatal(err)
				}
			}
			unsettle(t, dir)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := hookReadDir(t, func(n int) bool {
				if n == at {
					cancel()
				}
				return false
			})
			if err := s.rescan(ctx, forceScan); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
			if *n != at {
				t.Fatalf("%d reads of objects/pack, want %d", *n, at)
			}
		})
	}
}

// The .pack alone is deleted once it is listed: what is left looks like a lone idx,
// and the pack that replaces it was not listed.
func TestLookupSurvivesAListedPackDeletedFirst(t *testing.T) {
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("only its idx is left")
			p.install(t, dir)
			old, n := lastPack, 0
			// After the look that follows the listing, so that only the lone idx tells.
			hook(t, &afterNoPack, func() {
				if n++; n == 1 {
					p.install(t, dir)
				}
			})
			if err := os.Remove(old + ".pack"); err != nil {
				t.Fatal(err)
			}
			if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
			if n == 0 {
				t.Fatal("the scan saw no lone idx")
			}
		})
	}
}

// A scan saw a pack move, and the directory has its old time back before the scan ends.
// Its stat is then that of a settled directory, but the listing is not what it holds.
func TestScanThatSawAMoveKeepsNoSignature(t *testing.T) {
	for _, l := range lookups {
		t.Run(l.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			p, id := blobPack("installed after the listing")
			p.install(t, dir)
			if err := os.Remove(lastPack + ".pack"); err != nil { // the lone idx
				t.Fatal(err)
			}
			p.install(t, dir)
			repl := lastPack
			exts := []string{".pack", ".idx"}
			for _, ext := range exts {
				if err := os.Rename(repl+ext, repl+ext+".away"); err != nil {
					t.Fatal(err)
				}
			}
			age(t, dir)
			old := packStat(t, dir)
			moved := false
			hook(t, &afterNoPack, func() {
				if moved {
					return
				}
				moved = true
				for _, ext := range exts {
					if err := os.Rename(repl+ext+".away", repl+ext); err != nil {
						t.Fatal(err)
					}
				}
			})
			hook(t, &beforeKeep, func() {
				stamp(t, dir, old.ModTime())
				if !sameStat(old, packStat(t, dir)) {
					t.Skip("this file system shows the move in the stat")
				}
			})
			if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
				t.Fatalf("found %v, %v", ok, err)
			}
			if !moved {
				t.Fatal("the scan saw no lone idx")
			}
		})
	}
}

// objects/pack that cannot be opened for the second listing has moved, and nothing is
// read from it.
func TestPackDirectoryGoneBeforeTheSecondListing(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	pack := filepath.Join(dir, "pack")
	if err := os.RemoveAll(pack); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pack, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	n := hookReadDir(t, func(int) bool { return false })
	moved, err := s.packsMoved(context.Background(), packStat(t, dir), false, nil)
	if !moved || err != nil || *n != 0 {
		t.Fatalf("moved %v, %v, after %d reads, want true, nil, 0", moved, err, *n)
	}
}

// Many lone idx files cost one more listing of a recent directory, not one each.
func TestLoneIdxFilesCostOneListing(t *testing.T) {
	dir := newObjects(t)
	p, _ := blobPack("its pack is gone")
	for range 20 {
		p.install(t, dir)
		if err := os.Remove(lastPack + ".pack"); err != nil {
			t.Fatal(err)
		}
	}
	// Two reads make a listing: the entries, then the end. The scan lists, looks
	// again because the directory is recent, and once more for the lone files.
	unsettle(t, dir)
	n := hookReadDir(t, func(int) bool { return false })
	mustOpen(t, dir, Limits{})
	if *n != 6 {
		t.Fatalf("%d reads of objects/pack, want 6", *n)
	}
}

// Another call can scan between this call's scan and its lookup, which then reads the
// set the other one published. What that scan missed is not absent.
func TestLookupReadsAnotherCallsPartialScan(t *testing.T) {
	scans := []struct {
		name string
		scan func(t *testing.T, s *Store, repack func())
	}{
		{"packs moved", func(t *testing.T, s *Store, repack func()) {
			done := false
			hook(t, &afterList, func() {
				if !done {
					done = true
					repack()
				}
			})
			if err := s.rescan(context.Background(), forceScan); err != nil {
				t.Fatal(err)
			}
		}},
		{"cancelled", func(t *testing.T, s *Store, repack func()) {
			repack()
			// Settled, or the second listing would see the cancellation first.
			age(t, filepath.Dir(filepath.Dir(lastPack)))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hook(t, &afterList, cancel)
			if err := s.rescan(ctx, forceScan); !errors.Is(err, context.Canceled) {
				t.Fatalf("the other scan: %v", err)
			}
		}},
		{"failed", func(t *testing.T, s *Store, repack func()) {
			repack()
			pack := lastPack + ".pack"
			if err := os.Rename(pack, pack+".away"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pack, []byte("not a pack"), 0o444); err != nil {
				t.Fatal(err)
			}
			// Not recent, or that alone would make the set partial.
			age(t, filepath.Dir(filepath.Dir(lastPack)))
			if err := s.rescan(context.Background(), forceScan); !errors.Is(err, packfile.ErrCorrupt) {
				t.Fatalf("the other scan: %v", err)
			}
			if err := os.Remove(pack); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(pack+".away", pack); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, o := range scans {
		for _, l := range lookups {
			t.Run(l.name+"/"+o.name, func(t *testing.T) {
				dir := newObjects(t)
				s := mustOpen(t, dir, Limits{})
				p, id := blobPack("missed by another call")
				repack := repacker(t, dir, p)
				n := 0
				hook(t, &afterRescan, func() {
					if n++; n == 1 {
						o.scan(t, s, repack)
						if len(s.packs.Load().list) != 0 {
							t.Fatal("the other scan holds the object: nothing is tested")
						}
					}
				})
				if ok, err := l.call(s, context.Background(), id); !ok || err != nil {
					t.Fatalf("found %v, %v", ok, err)
				}
			})
		}
	}
}

// A directory that stands still settles an absence in one scan, and in two if it
// changed within the last tick.
func TestAbsenceInADirectoryThatStandsStill(t *testing.T) {
	_, id := blobPack("never written")
	for _, recent := range []bool{false, true} {
		for _, l := range lookups {
			name, most := l.name+"/not settled", 1
			if recent {
				name, most = l.name+"/within a tick", 2
			}
			t.Run(name, func(t *testing.T) {
				dir := newObjects(t)
				p, _ := blobPack("something else")
				s := mustOpen(t, dir, Limits{})
				p.install(t, dir)
				if !recent {
					unsettle(t, dir)
				}
				n := 0
				hook(t, &afterRescan, func() { n++ })
				if ok, err := l.call(s, context.Background(), id); !absent(ok, err) || n > most {
					t.Fatalf("found %v, %v after %d scans, want at most %d", ok, err, n, most)
				}
			})
		}
	}
}

// Readers and a repacker at full speed, without a hook. The object is always in a
// pack, so no reader may be told that it is absent.
func TestReadersDuringRepacks(t *testing.T) {
	dir := newObjects(t)
	// Enough files for a listing to take more than one read of the directory.
	fill, _ := blobPack("beside it")
	for range 60 {
		fill.install(t, dir)
	}
	p, id := blobPack("always there")
	repack := repacker(t, dir, p)
	s := mustOpen(t, dir, Limits{})
	var stop atomic.Bool
	var reads, wrong atomic.Int64
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_, _, err := s.Read(context.Background(), id, 1<<10)
				reads.Add(1)
				if errors.Is(err, packfile.ErrNotFound) {
					wrong.Add(1)
				}
			}
		}()
	}
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		repack()
	}
	stop.Store(true)
	wg.Wait()
	if n := wrong.Load(); n != 0 {
		t.Fatalf("%d of %d reads said the object is absent", n, reads.Load())
	}
}
