package gitproto

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestKeyOf(t *testing.T) {
	dir := t.TempDir()
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("keyOf of a missing file crashed: %v", r)
			}
		}()
		if k := keyOf(filepath.Join(dir, "missing")); k != (fileKey{}) {
			t.Errorf("a missing file has the key %+v", k)
		}
	}()
	p := filepath.Join(dir, "f")
	if err := os.WriteFile(p, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if k := keyOf(p); !k.ok || k.size != 3 || k.mod.IsZero() {
		t.Errorf("key %+v", k)
	}
}

func TestReplaceRefsBounds(t *testing.T) {
	defer func(old int) { packedRefsMax = old }(packedRefsMax)
	packedRefsMax = 16
	common := t.TempDir()
	check := func(name string, want bool) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%s: crashed instead of answering: %v", name, r)
			}
		}()
		if got := replaceRefs(common); got != want {
			t.Errorf("%s: replaceRefs = %v, want %v", name, got, want)
		}
	}
	check("neither refs/replace nor packed-refs", false)
	pr := filepath.Join(common, "packed-refs")
	if err := os.WriteFile(pr, bytes.Repeat([]byte("x"), 16), 0o644); err != nil {
		t.Fatal(err)
	}
	check("packed-refs at the bound", false)
	if err := os.WriteFile(pr, bytes.Repeat([]byte("x"), 17), 0o644); err != nil {
		t.Fatal(err)
	}
	check("packed-refs over the bound", true)
	if err := os.Remove(pr); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pr, 0o755); err != nil {
		t.Fatal(err)
	}
	check("packed-refs unreadable", true)
}

func TestCommitInfo(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, dir, "commit-graph", "write", "--reachable")
	var c graphCache
	g := c.get(filepath.Join(dir, ".git", "objects"))
	if g == nil {
		t.Fatal("no graph")
	}
	f := commitInfo(g)
	if _, _, _, ok := f(packfile.ID{1}); ok {
		t.Error("an unknown commit was answered")
	}
	head, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	id, err := packfile.ParseID(string(bytes.TrimSpace(head)))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, when, ok := f(id); !ok || when == 0 {
		t.Errorf("HEAD: ok=%v when=%d", ok, when)
	}
}

func TestGraphCacheCorrupt(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, dir, "commit-graph", "write", "--reachable")
	p := filepath.Join(dir, ".git", "objects", "info", "commit-graph")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("not a graph at all, not even close to one"), 0o644); err != nil {
		t.Fatal(err)
	}
	var c graphCache
	if g := c.get(filepath.Join(dir, ".git", "objects")); g != nil {
		t.Errorf("a corrupt graph was used: %v", g)
	}
}

// With no graph file the answer is nil without looking at the refs: the walk of
// refs/replace and the read of packed-refs are the cost of the guard.
func TestNoGraphSkipsTheReplaceRefsScan(t *testing.T) {
	common := t.TempDir()
	od := filepath.Join(common, "objects")
	if err := os.MkdirAll(filepath.Join(common, "refs", "replace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(od, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(common, "refs", "replace", "x"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scan := testing.AllocsPerRun(20, func() { replaceRefs(common) })
	get := testing.AllocsPerRun(20, func() {
		var c graphCache
		if c.get(od) != nil {
			t.Error("a graph where there is none")
		}
	})
	if get >= scan {
		t.Errorf("get without a graph allocates %v, no less than the refs scan (%v): it scanned", get, scan)
	}
}

func TestGraphCache(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	od := filepath.Join(dir, ".git", "objects")
	var c graphCache
	if c.get(od) != nil {
		t.Fatal("a graph where there is none")
	}
	if c.refused != 0 {
		t.Errorf("no graph file was counted as a refused graph (%d)", c.refused)
	}
	gitIn(t, dir, "commit-graph", "write", "--reachable")
	// The absence was cached; the new file shows in the stat.
	g := c.get(od)
	if g == nil || g.Len() != 1 {
		t.Fatalf("graph %v after it was written", g)
	}
	if c.get(od) != g {
		t.Error("an unchanged graph was loaded again")
	}
	// A replace ref: git ignores the graph, so do we.
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "two")
	gitIn(t, dir, "replace", "HEAD", "HEAD~1")
	if !replaceRefs(filepath.Join(dir, ".git")) {
		t.Error("a loose replace ref was not seen")
	}
	c = graphCache{}
	if c.get(od) != nil {
		t.Error("the graph is used with a replace ref")
	}
	gitIn(t, dir, "pack-refs", "--all")
	if !replaceRefs(filepath.Join(dir, ".git")) {
		t.Error("a packed replace ref was not seen")
	}
	gitIn(t, dir, "replace", "-d", "HEAD")
	if replaceRefs(filepath.Join(dir, ".git")) {
		t.Error("replace refs reported with none")
	}
	// The TTL: an entry older than graphTTL is read again.
	c = graphCache{}
	g1 := c.get(od)
	c.at = c.at.Add(-2 * graphTTL)
	if g2 := c.get(od); g1 == nil || g2 == nil || g1 == g2 {
		t.Error("an expired entry was kept")
	}
}
