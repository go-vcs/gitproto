package gitproto

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/odb"
)

// fixedClock freezes the clock of the refusal cache for one test.
func fixedClock(t *testing.T) time.Time {
	t.Helper()
	t0 := time.Now()
	old := now
	now = func() time.Time { return t0 }
	t.Cleanup(func() { now = old })
	return t0
}

// garbagePair writes a pack and an idx that are not, beside the real ones: git
// ignores a pair it is not asked about, the store refuses to open over it.
func garbagePair(t *testing.T, gitDir string) (pack, idx string) {
	t.Helper()
	base := filepath.Join(gitDir, "objects", "pack", "pack-"+strings.Repeat("f", 40))
	junk := []byte(strings.Repeat("not a pack ", 20))
	for _, ext := range []string{".pack", ".idx"} {
		if err := os.WriteFile(base+ext, junk, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return base + ".pack", base + ".idx"
}

// A refused open is remembered: the second call on a repository whose store was
// refused goes straight to git and reads no idx (N1 of the security review:
// 5.68 MB and ~400 allocations per call, for every request, under the store
// mutex). When objects/pack changes the open is tried again.
func TestRefusedOpenIsRemembered(t *testing.T) {
	gitDir, commit := bigRepo(t, 30000)
	pack, idx := garbagePair(t, gitDir)
	fixedClock(t)
	g := &GitRepo{Dir: gitDir}
	defer g.Close()
	ctx := context.Background()
	call := func() {
		got, err := g.CommonCommits(ctx, []string{commit})
		if err != nil || len(got) != 1 || got[0] != commit {
			t.Fatalf("CommonCommits: %v %v", got, err)
		}
	}
	first := allocated(call)
	second := allocated(call)
	const idxFloor = 600 << 10 // 30 000 entries of 28+ bytes
	if first < idxFloor {
		t.Fatalf("the first call allocated %d B: the control does not see an idx load", first)
	}
	if second > idxFloor/2 {
		t.Errorf("the second call allocated %d B (first %d): the refused open was not remembered", second, first)
	}
	t.Logf("first call %d B, second call %d B", first, second)
	if g.nativeStore().s != nil {
		t.Fatal("the store was opened over a garbage pack")
	}
	if g.nativeStore().refused == nil {
		t.Fatal("no refusal was kept")
	}

	// The directory changes (the pair goes): the open is tried again, and kept.
	os.Remove(pack)
	os.Remove(idx)
	packDir := filepath.Dir(pack)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(packDir, later, later); err != nil { // a mtime that is not the refused one, on any file system
		t.Fatal(err)
	}
	third := allocated(call)
	if third < idxFloor {
		t.Errorf("the call after objects/pack changed allocated %d B: the open was not tried again", third)
	}
	if g.nativeStore().s == nil || g.nativeStore().refused != nil {
		t.Errorf("after the change: store %v, refusal %v", g.nativeStore().s, g.nativeStore().refused)
	}
	if fourth := allocated(call); fourth > idxFloor/2 {
		t.Errorf("the call after the open allocated %d B: the idx was reloaded", fourth)
	}
}

// The same for an open refused for a limit: an idx total over the bound.
func TestOpenRefusedForALimitIsRemembered(t *testing.T) {
	gitDir, commit := bigRepo(t, 30000)
	old := nativeLimits
	nativeLimits.MaxIdxBytes = 1 << 20
	nativeLimits.MaxIdxTotalBytes = 1 << 10 // below the one idx
	t.Cleanup(func() { nativeLimits = old })
	fixedClock(t)
	g := &GitRepo{Dir: gitDir}
	defer g.Close()
	call := func() {
		got, err := g.CommonCommits(context.Background(), []string{commit})
		if err != nil || len(got) != 1 {
			t.Fatalf("CommonCommits: %v %v", got, err)
		}
	}
	call()
	if g.nativeStore().refused == nil || g.nativeStore().s != nil {
		t.Fatalf("store %v, refusal %v: the control does not see a refusal", g.nativeStore().s, g.nativeStore().refused)
	}
	if second := allocated(call); second > 300<<10 {
		t.Errorf("the second call allocated %d B", second)
	}
}

// The open of the store is under GitTimeout, and an open that the deadline
// stopped is not a refusal.
func TestGitTimeoutBoundsTheOpenOfTheStore(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), GitTimeout: time.Millisecond}
	defer g.Close()
	old := openStore
	defer func() { openStore = old }()
	openStore = func(ctx context.Context, _ string, _ odb.Limits) (*odb.Store, error) {
		<-ctx.Done()
		g.GitTimeout = DefaultGitTimeout // only the open is too slow
		return nil, ctx.Err()
	}
	called := false
	done, err := g.nativeRun(context.Background(), &storeHolder{g: g}, func(context.Context, objectStore) bool {
		called = true
		return true
	})
	// No error: git is asked instead (TestOpenSlowerThanGitTimeoutIsAnsweredByGit).
	if done || called || err != nil {
		t.Errorf("done=%v called=%v err=%v", done, called, err)
	}
	if g.nativeStore().slowUntil.IsZero() {
		t.Error("the slow open was not remembered")
	}
	if g.nativeStore().refused != nil {
		t.Error("an open the deadline stopped was remembered as a refusal")
	}
}

func TestRefusalHolds(t *testing.T) {
	dir := t.TempDir()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mt := fi.ModTime()
	settled := &refusal{pack: fi, at: mt.Add(refusalSettle + time.Second)}
	recent := &refusal{pack: fi, at: mt.Add(time.Second)}
	cases := []struct {
		name string
		r    *refusal
		cur  os.FileInfo
		at   time.Time
		want bool
	}{
		{"no refusal", nil, fi, mt, false},
		{"no stat", settled, nil, settled.at, false},
		{"settled, same directory", settled, fi, settled.at.Add(time.Second), true},
		{"another directory", settled, other, settled.at.Add(time.Second), false},
		{"settled, just under the ttl", settled, fi, settled.at.Add(refusalTTL - 1), true},
		{"settled, at the ttl", settled, fi, settled.at.Add(refusalTTL), false},
		{"recent, within the settle window", recent, fi, recent.at.Add(refusalSettle - 1), true},
		{"recent, at the settle window", recent, fi, recent.at.Add(refusalSettle), false},
	}
	for _, c := range cases {
		if got := c.r.holds(c.cur, c.at); got != c.want {
			t.Errorf("%s: holds = %v, want %v", c.name, got, c.want)
		}
	}
	// A directory that changed (size or mtime) is not the one refused.
	moved := &refusal{pack: fi, at: settled.at}
	later := mt.Add(time.Hour)
	if err := os.Chtimes(dir, later, later); err != nil {
		t.Fatal(err)
	}
	changed, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if moved.holds(changed, moved.at.Add(time.Second)) {
		t.Error("a directory whose mtime moved still held the refusal")
	}
}
