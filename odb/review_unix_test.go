//go:build unix

package odb

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
	"golang.org/x/sys/unix"
)

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := unix.Mkfifo(path, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
}

func TestFifoNeverBlocks(t *testing.T) {
	good, _ := blobPack("good")
	for _, c := range []string{"pack", "idx", "config", "packdir", "packdirlink"} {
		dir := newObjects(t)
		switch c {
		case "packdir":
			os.Remove(filepath.Join(dir, "pack"))
			mkfifo(t, filepath.Join(dir, "pack"))
		case "packdirlink":
			os.Remove(filepath.Join(dir, "pack"))
			mkfifo(t, filepath.Join(dir, "fifo"))
			if err := os.Symlink("fifo", filepath.Join(dir, "pack")); err != nil {
				t.Skipf("symlink: %v", err)
			}
		case "pack":
			mkfifo(t, filepath.Join(dir, "pack", "pack-f.pack"))
			os.WriteFile(filepath.Join(dir, "pack", "pack-f.idx"), make([]byte, 64), 0o644)
		case "idx":
			good.install(t, dir)
			fs, _ := filepath.Glob(filepath.Join(dir, "pack", "*.idx"))
			os.Remove(fs[0])
			mkfifo(t, fs[0])
		case "config":
			mkfifo(t, filepath.Join(filepath.Dir(dir), "config"))
		}
		within(t, "Open with a FIFO as "+c, 10*time.Second, func() {
			s, err := Open(dir, Limits{})
			if err == nil {
				s.Close()
			}
			if err == nil {
				t.Errorf("a FIFO as %s was accepted", c)
			}
		})
	}
}

// A FIFO put in place of objects/pack after Open must not hang the misses that
// rescan it, nor the ones queued behind them on the store's mutex.
func TestFifoAsPackDirectoryAfterOpenNeverBlocks(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	if err := os.Remove(filepath.Join(dir, "pack")); err != nil {
		t.Fatal(err)
	}
	mkfifo(t, filepath.Join(dir, "pack"))
	within(t, "misses", 10*time.Second, func() {
		done := make(chan error, 4)
		for i := 0; i < 4; i++ {
			go func(i int) {
				_, _, err := s.Read(context.Background(), packfile.ID{0xf1, byte(i)}, 10)
				done <- err
			}(i)
		}
		for i := 0; i < 4; i++ {
			err := <-done
			if err == nil || errors.Is(err, packfile.ErrNotFound) {
				t.Errorf("miss next to a FIFO objects/pack: %v, want a refusal", err)
			}
		}
	})
}

// objects/pack removed between its open and its listing is not an empty
// directory: nothing was listed, so no signature may be kept. One would answer
// "absent" for every pack, for as long as the directory shows that stat again.
func TestDirectoryRemovedWhileListedKeepsNoSignature(t *testing.T) {
	dir := newObjects(t)
	p, id := blobPack("restored")
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	settle(t, dir)
	pd := filepath.Join(dir, "pack")
	prev := listed
	t.Cleanup(func() { listed = prev })
	removed := false
	listed = func() {
		if !removed {
			removed = true
			if err := os.RemoveAll(pd); err != nil {
				t.Error(err)
			}
		}
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{0xe1}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("a miss while objects/pack was removed: %v, want ErrNotFound", err)
	}
	if !removed {
		t.Fatal("the miss did not list objects/pack")
	}
	if s.sig.fi != nil {
		t.Errorf("a listing that failed left a signature: %+v", s.sig)
	}
	// The directory comes back with its packs and its old time.
	if err := os.Mkdir(pd, 0o755); err != nil {
		t.Fatal(err)
	}
	p.install(t, dir)
	settle(t, dir)
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "restored" {
		t.Errorf("after objects/pack was restored: %q %v", d, err)
	}
}

// objects/pack removed after its listing, while the packs it named are opened:
// every one of them is then "not there yet" and skipped without an error. The
// scan must not remember the directory as holding none of them.
func TestDirectoryRemovedWhilePacksOpenKeepsNoSignature(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	p, id := blobPack("restored")
	p.install(t, dir)
	pd := filepath.Join(dir, "pack")
	// One fixed time for both settings: on Linux the restored directory can then
	// show the very stat the scan saw.
	old := time.Now().Add(-time.Hour)
	setTime := func() {
		t.Helper()
		if err := os.Chtimes(pd, old, old); err != nil {
			t.Fatal(err)
		}
	}
	setTime()
	prev := sys.open
	t.Cleanup(func() { sys.open = prev })
	removed := false
	sys.open = func(root *os.Root, name string) (*os.File, error) {
		if !removed && filepath.Ext(name) == ".pack" {
			removed = true
			if err := os.RemoveAll(pd); err != nil {
				t.Error(err)
			}
		}
		return prev(root, name)
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{0xe2}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("a miss while objects/pack was removed: %v, want ErrNotFound", err)
	}
	if !removed {
		t.Fatal("the miss did not open the pack")
	}
	if s.sig.fi != nil {
		t.Errorf("a directory removed while its packs were opened left a signature: %+v", s.sig)
	}
	if err := os.Mkdir(pd, 0o755); err != nil {
		t.Fatal(err)
	}
	p.install(t, dir)
	setTime()
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "restored" {
		t.Errorf("after objects/pack was restored: %q %v", d, err)
	}
}

func TestUnreadableDirectories(t *testing.T) {
	notRoot(t)
	// An objects directory that cannot be opened.
	dir := newObjects(t)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if s, err := Open(dir, Limits{}); err == nil {
		s.Close()
		t.Error("an unreadable objects directory was opened")
	}
	os.Chmod(dir, 0o755)
	// An objects/pack that cannot be listed.
	pd := filepath.Join(dir, "pack")
	if err := os.Chmod(pd, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(pd, 0o755) })
	s, err := Open(dir, Limits{})
	if err == nil {
		s.Close()
		t.Error("an unreadable objects/pack was opened")
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("an unreadable objects/pack gave %v, want the permission error itself", err)
	}
}

func TestSymlinksAreRefused(t *testing.T) {
	outside := t.TempDir()
	body := []byte("outside the objects directory")
	id := oid(packfile.Blob, body)

	// A symlinked pack.
	{
		src := newObjects(t)
		p, _ := blobPack("linked pack")
		p.install(t, src)
		dir := newObjects(t)
		for _, f := range packFiles(t, src) {
			if err := os.Symlink(f, filepath.Join(dir, "pack", filepath.Base(f))); err != nil {
				t.Skipf("symlink: %v", err)
			}
		}
		if s, err := Open(dir, Limits{}); err == nil {
			s.Close()
			t.Error("symlinked pack accepted")
		}
	}

	// A symlinked loose file.
	{
		src := newObjects(t)
		writeLoose(t, src, id, looseRaw("blob", body))
		dir := newObjects(t)
		h := id.String()
		os.MkdirAll(filepath.Join(dir, h[:2]), 0o755)
		if err := os.Symlink(filepath.Join(src, h[:2], h[2:]), filepath.Join(dir, h[:2], h[2:])); err != nil {
			t.Skipf("symlink: %v", err)
		}
		s := mustOpen(t, dir, Limits{})
		if _, _, err := s.Read(context.Background(), id, 100); err == nil {
			t.Error("symlinked loose file read")
		}
	}

	// A fan-out directory that leaves the objects directory.
	{
		writeLoose(t, outside, id, looseRaw("blob", body))
		dir := newObjects(t)
		h := id.String()
		if err := os.Symlink(filepath.Join(outside, h[:2]), filepath.Join(dir, h[:2])); err != nil {
			t.Skipf("symlink: %v", err)
		}
		s := mustOpen(t, dir, Limits{})
		if _, _, err := s.Read(context.Background(), id, 100); err == nil {
			t.Error("fan-out directory outside the objects directory followed")
		}
	}

	// objects/pack that leaves the objects directory.
	{
		out := newObjects(t)
		p, _ := blobPack("outside pack")
		p.install(t, out)
		dir := filepath.Join(t.TempDir(), "objects")
		os.MkdirAll(dir, 0o755)
		if err := os.Symlink(filepath.Join(out, "pack"), filepath.Join(dir, "pack")); err != nil {
			t.Skipf("symlink: %v", err)
		}
		if s, err := Open(dir, Limits{}); err == nil {
			s.Close()
			t.Error("objects/pack outside the objects directory followed")
		}
	}
}
