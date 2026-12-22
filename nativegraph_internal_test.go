package gitproto

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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

func TestGraphCache(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	od := filepath.Join(dir, ".git", "objects")
	var c graphCache
	if c.get(od) != nil {
		t.Fatal("a graph where there is none")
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
