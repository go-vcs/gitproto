//go:build unix

package odb

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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

// fixedTime returns a function that gives dir's pack directory one old time, the
// same at every call, so that a change inside it can leave its stat as it was.
func fixedTime(t *testing.T, dir string) func() {
	old := time.Now().Add(-time.Hour)
	return func() {
		t.Helper()
		if err := os.Chtimes(filepath.Join(dir, "pack"), old, old); err != nil {
			t.Fatal(err)
		}
	}
}

// replacePack puts a copy of the one .pack file of dir in its place: the same
// name and bytes, another file.
func replacePack(t *testing.T, dir string) {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "pack", "*.pack"))
	if err != nil || len(m) != 1 {
		t.Fatalf("packs: %v %v", m, err)
	}
	data, err := os.ReadFile(m[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m[0]+".new", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(m[0]+".new", m[0]); err != nil {
		t.Fatal(err)
	}
}

// A pack replaced by its own copy, the directory's time put back, leaves a
// settled directory with the same stat. Its objects are still there.
func TestPackReplacedInSettledDirectoryIsFound(t *testing.T) {
	dir := newObjects(t)
	p, id := blobPack("replaced")
	p.install(t, dir)
	setTime := fixedTime(t, dir)
	setTime()
	s := mustOpen(t, dir, Limits{})
	miss := func(b byte) {
		t.Helper()
		if _, _, err := s.Read(context.Background(), packfile.ID{0xe3, b}, 10); !errors.Is(err, packfile.ErrNotFound) {
			t.Fatalf("a miss: %v, want ErrNotFound", err)
		}
	}
	miss(0)
	lists := countListings(t)
	miss(1)
	if *lists != 0 {
		t.Fatalf("the directory did not settle: listed %d times", *lists)
	}
	replacePack(t, dir)
	setTime()
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "replaced" {
		t.Errorf("after the pack was replaced: %q %v", d, err)
	}
	for i := byte(2); i < 7; i++ {
		miss(i)
	}
	if *lists != 1 {
		t.Errorf("listed %d times after the pack was replaced, want 1", *lists)
	}
}

// A listing that stops at its bound drops no known pack: a replaced one must not
// bring the listing back at every lookup.
func TestReplacedPackKeepsListingBoundSkip(t *testing.T) {
	dir := newObjects(t)
	p, id := blobPack("replaced")
	p.install(t, dir)
	s := mustOpen(t, dir, Limits{})
	old := maxPackDirEntries
	maxPackDirEntries = 3
	t.Cleanup(func() { maxPackDirEntries = old })
	junk := func(i int) string { return filepath.Join(dir, "pack", "junk"+itoa(i)) }
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(junk(i), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	replacePack(t, dir)
	settle(t, dir)
	lists := countListings(t)
	for i := 0; i < 5; i++ {
		_, err := readBlob(t, s, id, 1<<10)
		wantMsg(t, "a replaced pack among too many entries", err, packfile.ErrLimit, "more than 3 entries")
	}
	if *lists != 1 {
		t.Errorf("listed %d times while nothing changed, want 1", *lists)
	}
	for i := 0; i < 4; i++ {
		if err := os.Remove(junk(i)); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "replaced" {
		t.Errorf("after the entries were removed: %q %v", d, err)
	}
}

// objects/pack renamed away while a pack is opened, then back: the pack was
// skipped as "not there yet", and the directory shows the stat the scan began
// with. The scan must not remember it as holding no such pack.
func TestDirectoryRenamedAwayAndBackKeepsNoSignature(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	p, id := blobPack("back again")
	p.install(t, dir)
	fixedTime(t, dir)()
	pd := filepath.Join(dir, "pack")
	prev := sys.open
	t.Cleanup(func() { sys.open = prev })
	moved := false
	sys.open = func(root *os.Root, name string) (*os.File, error) {
		if moved || filepath.Ext(name) != ".pack" {
			return prev(root, name)
		}
		moved = true
		if err := os.Rename(pd, pd+".away"); err != nil {
			t.Error(err)
		}
		f, err := prev(root, name)
		if err := os.Rename(pd+".away", pd); err != nil {
			t.Error(err)
		}
		return f, err
	}
	if _, _, err := s.Read(context.Background(), packfile.ID{0xe4}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("a miss while objects/pack was away: %v, want ErrNotFound", err)
	}
	if !moved {
		t.Fatal("the miss did not open the pack")
	}
	if d, err := readBlob(t, s, id, 1<<10); err != nil || string(d) != "back again" {
		t.Errorf("after objects/pack came back: %q %v", d, err)
	}
}

// Files of a listed pack are away when the scan looks at them, and back before
// it ends, the directory showing the stat the scan began with. The pack was
// skipped at its Lstat, before any open: the scan must not remember the
// directory as holding no such pack.
func TestListedPackAwayAtItsLstatKeepsNoSignature(t *testing.T) {
	for _, c := range []struct {
		name string
		exts []string
	}{
		{"both files", []string{".pack", ".idx"}},
		{"the idx alone", []string{".idx"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := newObjects(t)
			s := mustOpen(t, dir, Limits{})
			ids := map[string]packfile.ID{}
			var bases []string
			for i := 0; i < 3; i++ {
				p, id := blobPack("pack " + itoa(i))
				p.install(t, dir)
				ids[lastPack] = id
				bases = append(bases, lastPack)
			}
			sort.Strings(bases) // the order the scan takes them in
			setTime := fixedTime(t, dir)
			setTime()
			aside := t.TempDir()
			move := func(back bool) {
				for _, e := range c.exts {
					from, to := bases[1]+e, filepath.Join(aside, "p"+e)
					if back {
						from, to = to, from
					}
					if err := os.Rename(from, to); err != nil {
						t.Error(err)
					}
				}
				setTime()
			}
			// The open of the first pack takes the second away, and the open of
			// the third brings it back.
			var steps []string
			prev := sys.open
			swapOpen(t, func(root *os.Root, name string) (*os.File, error) {
				switch b := filepath.Base(name); {
				case len(steps) == 0 && b == filepath.Base(bases[0])+".pack":
					steps = append(steps, "away")
					move(false)
				case len(steps) == 1 && b == filepath.Base(bases[2])+".pack":
					steps = append(steps, "back")
					move(true)
				}
				return prev(root, name)
			})
			// A scan that skipped a pack is followed by another: look at the first.
			scans, got, during := 0, 0, 0
			hook(t, &afterRescan, func() {
				if scans++; scans == 1 {
					got, during = len(s.packs.Load().list), len(steps)
				}
			})
			if _, _, err := s.Read(context.Background(), packfile.ID{0xe5}, 10); !errors.Is(err, packfile.ErrNotFound) {
				t.Errorf("a miss while the pack was away: %v, want ErrNotFound", err)
			}
			if during != 2 {
				t.Fatalf("steps %v, %d of them in the first scan, want away and back within it", steps, during)
			}
			if got != 2 {
				t.Fatalf("the scan loaded %d packs, want 2: it did not skip the one that was away", got)
			}
			if _, err := readBlob(t, s, ids[bases[1]], 1<<10); err != nil {
				t.Errorf("after the pack came back: %v", err)
			}
		})
	}
}

// A listed pack is away when the scan looks at it, and back before the scan looks
// at its idx, the directory showing the stat the scan began with. It is no lone
// idx: the scan must not remember the directory as holding no such pack.
func TestListedPackBackBeforeItsIdxIsLookedAtKeepsNoSignature(t *testing.T) {
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	ids := map[string]packfile.ID{}
	var bases []string
	for i := 0; i < 2; i++ {
		p, id := blobPack("pack " + itoa(i))
		p.install(t, dir)
		ids[lastPack] = id
		bases = append(bases, lastPack)
	}
	sort.Strings(bases) // the order the scan takes them in
	setTime := fixedTime(t, dir)
	setTime()
	pack, aside := bases[1]+".pack", filepath.Join(t.TempDir(), "p.pack")
	// The open of the first pack takes the second away.
	var steps []string
	prev := sys.open
	swapOpen(t, func(root *os.Root, name string) (*os.File, error) {
		if len(steps) == 0 && filepath.Base(name) == filepath.Base(bases[0])+".pack" {
			steps = append(steps, "away")
			if err := os.Rename(pack, aside); err != nil {
				t.Error(err)
			}
			setTime()
		}
		return prev(root, name)
	})
	t.Cleanup(func() { afterNoPack = func() {} })
	afterNoPack = func() {
		if len(steps) != 1 {
			return
		}
		steps = append(steps, "back")
		if err := os.Rename(aside, pack); err != nil {
			t.Error(err)
		}
		setTime()
	}
	// A scan that skipped a pack is followed by another: look at the first.
	scans, got, during := 0, 0, 0
	hook(t, &afterRescan, func() {
		if scans++; scans == 1 {
			got, during = len(s.packs.Load().list), len(steps)
		}
	})
	if _, _, err := s.Read(context.Background(), packfile.ID{0xe7}, 10); !errors.Is(err, packfile.ErrNotFound) {
		t.Errorf("a miss while the pack was away: %v, want ErrNotFound", err)
	}
	if during != 2 {
		t.Fatalf("steps %v, %d of them in the first scan, want away and back within it", steps, during)
	}
	if got != 1 {
		t.Fatalf("the scan loaded %d packs, want 1: it did not skip the one that was away", got)
	}
	if _, err := readBlob(t, s, ids[bases[1]], 1<<10); err != nil {
		t.Errorf("after the pack came back: %v", err)
	}
}

// An idx without its pack is what an install in progress or a crash leaves. It
// must not bring the listing back at every miss.
func TestLoneIdxLetsTheDirectorySettle(t *testing.T) {
	dir := newObjects(t)
	p, _ := blobPack("no pack")
	p.install(t, dir)
	if err := os.Remove(lastPack + ".pack"); err != nil {
		t.Fatal(err)
	}
	settle(t, dir)
	s := mustOpen(t, dir, Limits{})
	lists := countListings(t)
	for i := byte(0); i < 5; i++ {
		if _, _, err := s.Read(context.Background(), packfile.ID{0xe6, i}, 10); !errors.Is(err, packfile.ErrNotFound) {
			t.Fatalf("a miss: %v, want ErrNotFound", err)
		}
	}
	if *lists > 1 {
		t.Errorf("listed %d times over a lone idx, want at most 1", *lists)
	}
}

// A pack that is listed but cannot be examined is an error, not an absence.
func TestListedPackWithoutSearchPermissionIsAnError(t *testing.T) {
	notRoot(t)
	dir := newObjects(t)
	s := mustOpen(t, dir, Limits{})
	ids := map[string]packfile.ID{}
	var bases []string
	for i := 0; i < 2; i++ {
		p, id := blobPack("listed, not searchable " + itoa(i))
		p.install(t, dir)
		ids[lastPack] = id
		bases = append(bases, lastPack)
	}
	sort.Strings(bases) // the order the scan takes them in
	pd := filepath.Join(dir, "pack")
	t.Cleanup(func() { os.Chmod(pd, 0o755) })
	// The search permission goes once the first pack has been read: earlier, the
	// listing itself can fail and the scan never examines a pack.
	prev, reads := sys.readAll, 0
	swapReadAll(t, func(r io.Reader, size int64) ([]byte, error) {
		b, err := prev(r, size)
		if reads++; reads == 1 {
			if err := os.Chmod(pd, 0o444); err != nil {
				t.Error(err)
			}
		}
		return b, err
	})
	// One scan, not a Read: a Read scans again, and that listing can fail too.
	err := s.scan(context.Background())
	if reads != 1 || len(s.packs.Load().list) != 1 {
		t.Fatalf("%d indexes read, %d packs loaded, want the first pack alone", reads, len(s.packs.Load().list))
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a listed pack whose Lstat is denied: %v, want the permission error", err)
	}
	if err := os.Chmod(pd, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readBlob(t, s, ids[bases[1]], 1<<10); err != nil {
		t.Errorf("once the directory is searchable again: %v", err)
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
