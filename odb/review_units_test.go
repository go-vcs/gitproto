package odb

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// Unit tests of the pieces the review round added, each pinned from both sides
// of its guard.

func TestPackAcquireAndLease(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Skip(err)
	}
	p := &pack{f: f}
	if p.acquire() {
		t.Error("acquired a pack with no reference left")
	}
	p.refs.Store(1)
	within(t, "acquire", 2*time.Second, func() {
		if !p.acquire() {
			t.Error("a live pack was not acquired")
		}
	})
	if r := p.refs.Load(); r != 2 {
		t.Fatalf("refs = %d, want 2", r)
	}
	l := &lease{}
	if !l.take(p) || !l.take(p) {
		t.Fatal("take refused a live pack")
	}
	if r := p.refs.Load(); r != 3 {
		t.Errorf("a lease taking the same pack twice holds %d references, want 1", r-2)
	}
	l.release()
	if r := p.refs.Load(); r != 2 {
		t.Errorf("refs after release = %d, want 2", r)
	}
	p.unref()
	p.unref()
	if _, err := f.Stat(); err == nil {
		t.Error("the descriptor stays open after the last reference")
	}
}

func TestSysReadAllError(t *testing.T) {
	boom := errors.New("boom")
	if _, err := sys.readAll(iotest.ErrReader(boom), 8); !errors.Is(err, boom) {
		t.Errorf("a failing read: %v", err)
	}
	b, err := sys.readAll(io.LimitReader(zeroReader{}, 1000), 10)
	if err != nil || len(b) != 1000 {
		t.Errorf("a longer read than its hint: %d bytes, %v", len(b), err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { return len(p), nil }

func TestOpenRegularChecksTheOpenedDescriptor(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, _, err := openRegular(root, "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	other, _ := os.Stat(filepath.Join(dir, "b"))
	swapStat(t, func(*os.File) (fs.FileInfo, error) { return other, nil })
	_, _, err = openRegular(root, "a", "file a")
	wantMsg(t, "another file", err, packfile.ErrCorrupt, "changed while it was opened")

	dfi, _ := os.Stat(dir)
	swapStat(t, func(*os.File) (fs.FileInfo, error) { return dfi, nil })
	_, _, err = openRegular(root, "a", "file a")
	wantMsg(t, "a directory", err, packfile.ErrCorrupt, "not a regular file")
}

func TestSmallFileReadFailures(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range []string{"alternates", "config"} {
		dir := newObjects(t)
		switch c {
		case "alternates":
			os.MkdirAll(filepath.Join(dir, "info"), 0o755)
			os.WriteFile(filepath.Join(dir, "info", "alternates"), []byte("# nothing\n"), 0o644)
		case "config":
			os.WriteFile(filepath.Join(filepath.Dir(dir), "config"), []byte("[core]\n"), 0o644)
		}
		old := sys.readAll
		swapReadAll(t, func(io.Reader, int64) ([]byte, error) { return nil, boom })
		_, err := Open(dir, Limits{})
		if !errors.Is(err, boom) {
			t.Errorf("%s: a failing read gave %v", c, err)
		}
		sys.readAll = old
	}
}

func TestConfigStatFailure(t *testing.T) {
	dir := newObjects(t)
	os.WriteFile(filepath.Join(filepath.Dir(dir), "config"), []byte("[core]\n"), 0o644)
	boom := errors.New("boom")
	swapStat(t, func(*os.File) (fs.FileInfo, error) { return nil, boom })
	if _, err := Open(dir, Limits{}); !errors.Is(err, boom) {
		t.Errorf("a config that cannot be stat'ed: %v", err)
	}
}

func TestRescanSharing(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	p, _ := blobPack("rescan sharing")
	p.install(t, dir)
	// A scan begun after the miss (started moved on) answers for the caller.
	if err := s.rescan(context.Background(), s.started.Load()-1); err != nil {
		t.Fatal(err)
	}
	if n := len(s.packs.Load().list); n != 0 {
		t.Fatalf("a shared scan listed the directory: %d packs", n)
	}
	if err := s.rescan(context.Background(), s.started.Load()); err != nil {
		t.Fatal(err)
	}
	if n := len(s.packs.Load().list); n != 1 {
		t.Fatalf("a scan after the miss found %d packs, want 1", n)
	}
	s.Close()
	if err := s.rescan(context.Background(), forceScan); !errors.Is(err, ErrClosed) {
		t.Errorf("rescan of a closed store: %v", err)
	}
}

func TestPackDirectoryListingBound(t *testing.T) {
	old := maxPackDirEntries
	maxPackDirEntries = 10
	t.Cleanup(func() { maxPackDirEntries = old })
	dir := newObjects(t)
	for i := 0; i < 10; i++ {
		os.WriteFile(filepath.Join(dir, "pack", "junk"+itoa(i)), nil, 0o644)
	}
	mustOpen(t, dir, Limits{})
	os.WriteFile(filepath.Join(dir, "pack", "junk10"), nil, 0o644)
	_, err := Open(dir, Limits{})
	wantMsg(t, "11 entries", err, packfile.ErrLimit, "more than 10 entries")
}

func TestPackDirectoryThatIsAFile(t *testing.T) {
	dir := newObjects(t)
	os.Remove(filepath.Join(dir, "pack"))
	os.WriteFile(filepath.Join(dir, "pack"), []byte("not a directory"), 0o644)
	within(t, "Open", 10*time.Second, func() {
		if s, err := Open(dir, Limits{}); err == nil {
			s.Close()
			t.Error("objects/pack as a file accepted")
		}
	})
}

func TestSettledDirectoryIsListedOnce(t *testing.T) {
	dir := newObjects(t)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "pack"), old, old); err != nil {
		t.Fatal(err)
	}
	lists := 0
	prev := listed
	listed = func() { lists++ }
	t.Cleanup(func() { listed = prev })
	s := mustOpen(t, dir, Limits{})
	for i := 0; i < 5; i++ {
		if _, _, err := s.Read(context.Background(), packfile.ID{7, byte(i)}, 10); !errors.Is(err, packfile.ErrNotFound) {
			t.Fatal(err)
		}
	}
	if lists != 1 {
		t.Errorf("a settled, unchanged directory was listed %d times, want 1", lists)
	}
	// A directory that changed within the settle window is listed by each miss.
	dir2 := newObjects(t)
	lists = 0
	s2 := mustOpen(t, dir2, Limits{})
	for i := 0; i < 3; i++ {
		s2.Read(context.Background(), packfile.ID{8, byte(i)}, 10)
	}
	if lists != 4 {
		t.Errorf("a fresh directory was listed %d times, want 4", lists)
	}
}

// One remembered bad pack must not switch the settled-directory skip off: the
// misses that follow cost two Lstat calls, not a listing.
func TestBadPackKeepsSettledDirectorySkip(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	bad := filepath.Join(dir, "pack", "pack-zzbad")
	pack := append([]byte("PACK\x00\x00\x00\x02"), make([]byte, 24)...)
	idx := append([]byte("\xfftOc\x00\x00\x00\x02"), make([]byte, 92)...)
	if err := os.WriteFile(bad+".pack", pack, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad+".idx", idx, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "pack"), old, old); err != nil {
		t.Fatal(err)
	}
	lists := 0
	prev := listed
	listed = func() { lists++ }
	t.Cleanup(func() { listed = prev })
	for i := 0; i < 6; i++ {
		_, _, err := s.Read(context.Background(), packfile.ID{0xb1, byte(i)}, 10)
		wantMsg(t, "miss next to a bad pack", err, packfile.ErrCorrupt)
	}
	// The first miss lists (the directory changed since Open); the rest skip.
	if lists != 1 {
		t.Errorf("a settled directory with one bad pack was listed %d times, want 1", lists)
	}
	// The bad pack changes in place: the directory mtime does not move, the
	// pack's stat does, so the next miss must look again.
	if err := os.WriteFile(bad+".idx", append(idx, 0), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "pack"), old, old); err != nil {
		t.Fatal(err)
	}
	s.Read(context.Background(), packfile.ID{0xb2}, 10)
	if lists != 2 {
		t.Errorf("a bad pack that changed did not trigger a listing: %d, want 2", lists)
	}
	// The bad pack is removed: the miss is a plain absence again.
	os.Remove(bad + ".pack")
	os.Remove(bad + ".idx")
	os.Chtimes(filepath.Join(dir, "pack"), old, old)
	if _, _, err := s.Read(context.Background(), packfile.ID{0xb3}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("after the bad pack went away: %v, want ErrNotFound", err)
	}
}

func TestDefaultLimitsAreDerivedAndBounded(t *testing.T) {
	l, err := Limits{}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if l.MaxDeltaWork != 256*int64(l.MaxObjectBytes) {
		t.Errorf("MaxDeltaWork %d, want 256 x MaxObjectBytes (a depth-250 chain)", l.MaxDeltaWork)
	}
	if l.MaxIdxTotalBytes != 2*l.MaxIdxBytes {
		t.Errorf("MaxIdxTotalBytes %d, want twice MaxIdxBytes", l.MaxIdxTotalBytes)
	}
	if _, err := (Limits{MaxIdxBytes: maxIdxCeiling() + 1}).withDefaults(); err == nil {
		t.Error("a MaxIdxBytes above the ceiling was accepted")
	}
	if _, err := (Limits{MaxIdxBytes: maxIdxCeiling()}).withDefaults(); err != nil {
		t.Errorf("a MaxIdxBytes at the ceiling was refused: %v", err)
	}
	if _, err := (Limits{MaxIdxBytes: math.MaxInt64}).withDefaults(); err == nil {
		t.Error("MaxIdxBytes = MaxInt64 was accepted")
	}
	prev := intBits
	intBits = 32
	t.Cleanup(func() { intBits = prev })
	l, err = Limits{}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if l.MaxIdxBytes != 1<<27 || l.MaxIdxTotalBytes != 1<<28 {
		t.Errorf("32-bit defaults %d / %d, want 128 MiB / 256 MiB", l.MaxIdxBytes, l.MaxIdxTotalBytes)
	}
	if _, err := (Limits{MaxIdxBytes: math.MaxInt32}).withDefaults(); err == nil {
		t.Error("32-bit: a MaxIdxBytes of 2^31-1 (size+1 overflows an int) was accepted")
	}
	if _, err := (Limits{MaxIdxBytes: math.MaxInt32 - 1}).withDefaults(); err != nil {
		t.Errorf("32-bit: the largest allowed MaxIdxBytes was refused: %v", err)
	}
}

func TestHugeIdxTotalDoesNotOverflow(t *testing.T) {
	dir := newObjects(t)
	for i := 0; i < 2; i++ {
		p, _ := blobPack("huge " + itoa(i))
		p.install(t, dir)
	}
	s, err := Open(dir, Limits{MaxIdxTotalBytes: math.MaxInt64})
	if err != nil {
		t.Fatalf("a limit of MaxInt64: %v", err)
	}
	s.Close()
}

// A Read that races Close gets ErrClosed, not the file system's own error.
func TestReadRacingCloseReturnsErrClosed(t *testing.T) {
	dir := newObjects(t)
	body := []byte("loose object")
	id := oid(packfile.Blob, body)
	writeLoose(t, dir, id, looseRaw("blob", body))
	s := mustOpen(t, dir, Limits{})
	prev := sys.open
	t.Cleanup(func() { sys.open = prev })
	sys.open = func(root *os.Root, name string) (*os.File, error) {
		s.Close() // the close lands between the Lstat and the open
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrClosed}
	}
	if _, _, err := s.Read(context.Background(), id, 100); !errors.Is(err, ErrClosed) {
		t.Errorf("Read racing Close: %v, want ErrClosed", err)
	}
	if _, _, err := s.Type(context.Background(), id); !errors.Is(err, ErrClosed) {
		t.Errorf("Type racing Close: %v, want ErrClosed", err)
	}
	// An already-closed error on a store that is NOT closed is left alone.
	sys.open = prev
	open := mustOpen(t, newObjects(t), Limits{})
	if got := open.mapClosed(fs.ErrClosed); !errors.Is(got, fs.ErrClosed) || errors.Is(got, ErrClosed) {
		t.Errorf("mapClosed on an open store: %v", got)
	}
}

// settledWithBadPack opens a store, then plants a corrupt pack pair and makes
// the directory look settled; one miss remembers the bad pair. It returns the
// listing counter, which the caller reads.
func settledWithBadPack(t *testing.T) (s *Store, bad string, lists *int) {
	t.Helper()
	dir := newObjects(t)
	s = mustOpen(t, dir, Limits{})
	bad = filepath.Join(dir, "pack", "pack-zzbad")
	pack := append([]byte("PACK\x00\x00\x00\x02"), make([]byte, 24)...)
	idx := append([]byte("\xfftOc\x00\x00\x00\x02"), make([]byte, 92)...)
	if err := os.WriteFile(bad+".pack", pack, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad+".idx", idx, 0o644); err != nil {
		t.Fatal(err)
	}
	settle(t, dir)
	n := 0
	lists = &n
	prev := listed
	listed = func() { n++ }
	t.Cleanup(func() { listed = prev })
	if _, _, err := s.Read(context.Background(), packfile.ID{0xc0}, 10); !errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("first miss: %v", err)
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{0xc1}, 10); !errors.Is(err, packfile.ErrCorrupt) || n != 1 {
		t.Fatalf("second miss: %v after %d listings, want a skip after 1", err, n)
	}
	return s, bad, lists
}

func settle(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "pack"), old, old); err != nil {
		t.Fatal(err)
	}
}

// Each of the bad pack's two files, changed or removed alone, must bring the
// listing back although the directory's own mtime did not move.
func TestBadPackFilesAreEachWatched(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(t *testing.T, bad string)
	}{
		{"pack grows", func(t *testing.T, bad string) {
			f, err := os.OpenFile(bad+".pack", os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.Write([]byte{1})
			f.Close()
		}},
		{"idx grows", func(t *testing.T, bad string) {
			f, err := os.OpenFile(bad+".idx", os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.Write([]byte{1})
			f.Close()
		}},
		{"pack removed", func(t *testing.T, bad string) { os.Remove(bad + ".pack") }},
		{"idx removed", func(t *testing.T, bad string) { os.Remove(bad + ".idx") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, bad, lists := settledWithBadPack(t)
			// The directory keeps the very mtime it was settled with, so that
			// only the bad pair's own stat can bring the listing back.
			pdir := filepath.Dir(bad)
			di, err := os.Stat(pdir)
			if err != nil {
				t.Fatal(err)
			}
			c.do(t, bad)
			if err := os.Chtimes(pdir, di.ModTime(), di.ModTime()); err != nil {
				t.Fatal(err)
			}
			before := *lists
			s.Read(context.Background(), packfile.ID{0xc2}, 10)
			if *lists != before+1 {
				t.Errorf("%s: %d listings after the change, want %d", c.name, *lists-before, 1)
			}
		})
	}
}

// A bad pack whose pack file is deleted leaves a lone idx. The store forgets the
// pair: remembered, it would bring the listing back at every miss.
func TestBadPackDeletedLetsTheDirectorySettle(t *testing.T) {
	s, bad, lists := settledWithBadPack(t)
	dir := filepath.Dir(filepath.Dir(bad))
	pack, err := os.ReadFile(bad + ".pack")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bad + ".pack"); err != nil {
		t.Fatal(err)
	}
	settle(t, dir)
	before := *lists
	for i := byte(0); i < 5; i++ {
		if _, _, err := s.Read(context.Background(), packfile.ID{0xc3, i}, 10); !errors.Is(err, packfile.ErrNotFound) {
			t.Fatalf("a miss once the bad pack is deleted: %v, want ErrNotFound", err)
		}
	}
	if got := *lists - before; got != 1 {
		t.Errorf("listed %d times after the bad pack was deleted, want 1", got)
	}
	// Forgotten is not trusted: the same bytes put back are refused again.
	if err := os.WriteFile(bad+".pack", pack, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{0xc4}, 10); !errors.Is(err, packfile.ErrCorrupt) {
		t.Errorf("a miss once the bad pack is back: %v, want ErrCorrupt", err)
	}
}

// listPacks must return a read error, not an empty list that reads as absence.
func TestListPacksReadError(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	d, err := os.Open(filepath.Join(dir, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if names, err := s.listPacks(context.Background(), d); err == nil {
		t.Errorf("a closed directory listed as %v with no error", names)
	}
}

// A call on a closed store answers ErrClosed before it looks at its context.
func TestClosedStoreAnswersBeforeContext(t *testing.T) {
	s := mustOpen(t, newObjects(t), Limits{})
	s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.Read(ctx, packfile.ID{1}, 10); !errors.Is(err, ErrClosed) {
		t.Errorf("Read: %v, want ErrClosed", err)
	}
	if _, _, err := s.Type(ctx, packfile.ID{1}); !errors.Is(err, ErrClosed) {
		t.Errorf("Type: %v, want ErrClosed", err)
	}
}
