package odb

import (
	"context"
	"errors"
	"io"
	"io/fs"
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
	if err := s.rescan(s.started.Load() - 1); err != nil {
		t.Fatal(err)
	}
	if n := len(*s.packs.Load()); n != 0 {
		t.Fatalf("a shared scan listed the directory: %d packs", n)
	}
	if err := s.rescan(s.started.Load()); err != nil {
		t.Fatal(err)
	}
	if n := len(*s.packs.Load()); n != 1 {
		t.Fatalf("a scan after the miss found %d packs, want 1", n)
	}
	s.Close()
	if err := s.rescan(forceScan); !errors.Is(err, ErrClosed) {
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
