package odb

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// packFiles returns the paths of the only pack of repo and of its idx.
func onlyPackOf(t *testing.T, repo string) (pack, idx string) {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(objDir(repo), "pack", "*.pack"))
	if err != nil || len(m) != 1 {
		t.Fatalf("packs = %v, %v; want one", m, err)
	}
	return m[0], m[0][:len(m[0])-len(".pack")] + ".idx"
}

// pruneSkip skips where a file that is open cannot be removed (Windows).
func pruneSkip(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("an open file cannot be removed on Windows: the pack the store holds open stays")
	}
}

// A store that outlives a gc must not answer from a pack the repository no
// longer has: the open descriptor keeps the deleted file readable, and an
// answer from it makes a caller believe an object is present that git no longer
// finds (the security re-review's TestPrunedUnderTheStore).
func TestPrunedPackIsNotAnAnswer(t *testing.T) {
	pruneSkip(t)
	for _, tc := range []struct {
		name  string
		files func(pack, idx string) []string
	}{
		{"pack only (its idx stays listed)", func(pack, _ string) []string { return []string{pack} }},
		{"pack and idx", func(pack, idx string) []string { return []string{pack, idx} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t, 6)
			git(t, repo, "repack", "-adf")
			git(t, repo, "prune-packed")
			objs := allObjects(t, repo)
			s := mustOpen(t, objDir(repo), Limits{})
			compareAll(t, s, objs)
			pack, idx := onlyPackOf(t, repo)
			for _, f := range tc.files(pack, idx) {
				must(t, os.Remove(f))
			}
			ctx := context.Background()
			for _, o := range objs {
				if _, ok, err := s.Type(ctx, o.id); err != nil || ok {
					t.Fatalf("Type(%s) = %v, %v after the pack was removed; want a miss", o.id, ok, err)
				}
				if _, _, err := s.Read(ctx, o.id, 1<<30); err == nil {
					t.Fatalf("Read(%s) answered from a pack that is gone", o.id)
				}
			}
			if n := len(s.packs.Load().list); n != 0 {
				t.Fatalf("%d packs still listed", n)
			}
		})
	}
}

// A pack replaced by another file under the same name is loaded again by the
// next scan, and the objects it holds are still answered.
func TestPackReplacedUnderTheSameName(t *testing.T) {
	pruneSkip(t)
	repo := newRepo(t, 6)
	git(t, repo, "repack", "-adf")
	git(t, repo, "prune-packed")
	objs := allObjects(t, repo)
	s := mustOpen(t, objDir(repo), Limits{})
	compareAll(t, s, objs)
	pack, _ := onlyPackOf(t, repo)
	old := s.packs.Load().list[0]

	data, err := os.ReadFile(pack)
	must(t, err)
	tmp := pack + ".new"
	must(t, os.WriteFile(tmp, data, 0o444))
	must(t, os.Rename(tmp, pack))

	must(t, s.rescan(context.Background(), forceScan))
	ps := s.packs.Load().list
	if len(ps) != 1 || ps[0] == old {
		t.Fatalf("the replaced pack was not loaded again (%d packs, same pack %v)", len(ps), len(ps) == 1 && ps[0] == old)
	}
	compareAll(t, s, objs)
}
