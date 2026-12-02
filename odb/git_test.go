package odb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// git runs git: in tests only, as the oracle.
func git(t testing.TB, dir string, args ...string) []byte {
	t.Helper()
	if testing.Short() {
		t.Skip("git oracle tests are skipped in -short mode (the mutation sweep runs -short)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a",
		"GIT_COMMITTER_EMAIL=a@example.com", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, errb.String())
	}
	return out.Bytes()
}

// commits adds n commits that each change a large text file a little (so that
// git delta-compresses the versions) plus a few other objects.
func commits(t testing.TB, repo string, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		lines := make([]string, 300)
		if old, err := os.ReadFile(filepath.Join(repo, "data.txt")); err == nil {
			lines = strings.Split(strings.TrimSuffix(string(old), "\n"), "\n")
		} else {
			for l := range lines {
				lines[l] = fmt.Sprintf("line %d of the shared text, with some padding to make it longer", l)
			}
		}
		lines[(i*13)%300] = fmt.Sprintf("line changed in revision %d", i)
		var b strings.Builder
		b.WriteString(strings.Join(lines, "\n") + "\n")
		must(t, os.WriteFile(filepath.Join(repo, "data.txt"), []byte(b.String()), 0o644))
		must(t, os.MkdirAll(filepath.Join(repo, "sub", "dir"), 0o755))
		must(t, os.WriteFile(filepath.Join(repo, "sub", "dir", "f"+strconv.Itoa(i%5)), []byte(b.String()[:200+i]), 0o644))
		git(t, repo, "add", "-A")
		git(t, repo, "commit", "-q", "-m", "c"+strconv.Itoa(i))
	}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newRepo(t testing.TB, n int) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "r")
	must(t, os.MkdirAll(repo, 0o755))
	git(t, repo, "init", "-q", "--object-format=sha1")
	must(t, os.WriteFile(filepath.Join(repo, "empty"), nil, 0o644))
	big := make([]byte, 300_000)
	for i := range big {
		big[i] = byte(i * i >> 3)
	}
	must(t, os.WriteFile(filepath.Join(repo, "big.bin"), big, 0o644))
	commits(t, repo, 0, n)
	git(t, repo, "tag", "-a", "-m", "annotated", "v1")
	return repo
}

type refObj struct {
	id   packfile.ID
	typ  packfile.Type
	data []byte
}

// allObjects asks git for every object: `cat-file --batch-all-objects --batch`.
func allObjects(t testing.TB, repo string) []refObj {
	t.Helper()
	out := git(t, repo, "cat-file", "--batch-all-objects", "--batch")
	var res []refObj
	for len(out) > 0 {
		nl := bytes.IndexByte(out, '\n')
		f := strings.Fields(string(out[:nl]))
		id, err := packfile.ParseID(f[0])
		must(t, err)
		size, _ := strconv.Atoi(f[2])
		var ty packfile.Type
		switch f[1] {
		case "commit":
			ty = packfile.Commit
		case "tree":
			ty = packfile.Tree
		case "blob":
			ty = packfile.Blob
		case "tag":
			ty = packfile.Tag
		default:
			t.Fatalf("type %q", f[1])
		}
		res = append(res, refObj{id, ty, out[nl+1 : nl+1+size]})
		out = out[nl+1+size+1:]
	}
	return res
}

func compareAll(t testing.TB, s *Store, objs []refObj) {
	t.Helper()
	ctx := context.Background()
	for _, o := range objs {
		ty, ok, err := s.Type(ctx, o.id)
		if err != nil || !ok || ty != o.typ {
			t.Fatalf("Type(%s) = %v %v %v, want %v", o.id, ty, ok, err, o.typ)
		}
		ty, data, err := s.Read(ctx, o.id, 1<<30)
		if err != nil {
			t.Fatalf("Read(%s): %v", o.id, err)
		}
		if ty != o.typ || !bytes.Equal(data, o.data) {
			t.Fatalf("Read(%s) = %v %d bytes, want %v %d bytes", o.id, ty, len(data), o.typ, len(o.data))
		}
	}
}

func objDir(repo string) string { return filepath.Join(repo, ".git", "objects") }

func TestOracleLoose(t *testing.T) {
	repo := newRepo(t, 8)
	objs := allObjects(t, repo)
	if len(objs) < 40 {
		t.Fatalf("only %d objects", len(objs))
	}
	s := mustOpen(t, objDir(repo), Limits{})
	if n := len(*s.packs.Load()); n != 0 {
		t.Fatalf("%d packs in a loose repo", n)
	}
	compareAll(t, s, objs)
}

// chainStats walks every packed object and reports the deepest chain and the
// number of REF_DELTA and OFS_DELTA entries met.
func chainStats(t testing.TB, s *Store) (depth, refs, ofs int) {
	t.Helper()
	for _, p := range *s.packs.Load() {
		for i := 0; i < p.idx.n; i++ {
			c, err := s.walk(context.Background(), p, p.idx.offset(i))
			must(t, err)
			if d := len(c.steps) - 1; d > depth {
				depth = d
			}
			for _, st := range c.steps {
				switch st.h.kind {
				case kindRefDelta:
					refs++
				case kindOfsDelta:
					ofs++
				}
			}
		}
	}
	return
}

func TestOraclePackedDeepChains(t *testing.T) {
	repo := newRepo(t, 70)
	git(t, repo, "repack", "-adf", "--depth=50", "--window=100")
	objs := allObjects(t, repo)
	s := mustOpen(t, objDir(repo), Limits{VerifyPacked: true})
	if len(*s.packs.Load()) == 0 {
		t.Fatal("no pack")
	}
	depth, _, ofs := chainStats(t, s)
	if depth < 10 || ofs == 0 {
		t.Fatalf("fixture too shallow: depth %d, %d OFS_DELTA", depth, ofs)
	}
	t.Logf("%d objects, deepest chain %d", len(objs), depth)
	compareAll(t, s, objs)
}

func TestOracleRefDelta(t *testing.T) {
	repo := newRepo(t, 30)
	git(t, repo, "-c", "repack.useDeltaBaseOffset=false", "repack", "-adf", "--depth=20", "--window=50")
	objs := allObjects(t, repo)
	s := mustOpen(t, objDir(repo), Limits{VerifyPacked: true})
	if _, refs, _ := chainStats(t, s); refs == 0 {
		t.Fatal("no REF_DELTA in the fixture")
	}
	compareAll(t, s, objs)
}

func TestOracleGC(t *testing.T) {
	repo := newRepo(t, 12)
	git(t, repo, "gc", "-q")
	s := mustOpen(t, objDir(repo), Limits{})
	compareAll(t, s, allObjects(t, repo))
}

// A store opened before a gc finds the packs the gc installs (and the loose
// objects it removed) through the rescan on a miss.
func TestPackAddedAfterOpen(t *testing.T) {
	repo := newRepo(t, 6)
	s := mustOpen(t, objDir(repo), Limits{})
	before := allObjects(t, repo)
	compareAll(t, s, before)
	commits(t, repo, 100, 5)
	git(t, repo, "repack", "-adf")
	git(t, repo, "prune-packed")
	if n := len(*s.packs.Load()); n != 0 {
		t.Fatalf("%d packs before the rescan", n)
	}
	compareAll(t, s, allObjects(t, repo))
	if n := len(*s.packs.Load()); n != 1 {
		t.Fatalf("%d packs after the rescan", n)
	}
}

func TestMixedLooseAndPacked(t *testing.T) {
	repo := newRepo(t, 10)
	git(t, repo, "repack", "-adf")
	commits(t, repo, 200, 4)
	s := mustOpen(t, objDir(repo), Limits{})
	compareAll(t, s, allObjects(t, repo))
}

func TestAbsentObject(t *testing.T) {
	repo := newRepo(t, 3)
	git(t, repo, "repack", "-adf")
	s := mustOpen(t, objDir(repo), Limits{})
	var id packfile.ID
	id[0], id[19] = 0xab, 0xcd
	_, ok, err := s.Type(context.Background(), id)
	if ok || err != nil {
		t.Fatalf("Type = %v %v", ok, err)
	}
	_, _, err = s.Read(context.Background(), id, 100)
	if !errors.Is(err, packfile.ErrNotFound) {
		t.Fatalf("Read = %v", err)
	}
}

func TestConcurrentReads(t *testing.T) {
	repo := newRepo(t, 20)
	git(t, repo, "repack", "-adf", "--depth=30")
	objs := allObjects(t, repo)
	s := mustOpen(t, objDir(repo), Limits{})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			compareAll(t, s, objs)
		}()
	}
	wg.Wait()
}

func TestMaxClampsAndRefuses(t *testing.T) {
	repo := newRepo(t, 3)
	git(t, repo, "repack", "-adf")
	objs := allObjects(t, repo)
	s := mustOpen(t, objDir(repo), Limits{})
	var big refObj
	for _, o := range objs {
		if len(o.data) > len(big.data) {
			big = o
		}
	}
	_, _, err := s.Read(context.Background(), big.id, len(big.data)-1)
	if !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("max below size: %v", err)
	}
	if _, d, err := s.Read(context.Background(), big.id, len(big.data)); err != nil || len(d) != len(big.data) {
		t.Fatalf("max at size: %v", err)
	}
	// a loose big object too
	repo2 := newRepo(t, 2)
	s2 := mustOpen(t, objDir(repo2), Limits{})
	if _, _, err := s2.Read(context.Background(), big.id, 10); err == nil {
		// ids differ between repos only by commit objects; the blob is shared
		t.Log("blob present in both repos")
	}
	bigBlob := oid(packfile.Blob, func() []byte {
		for _, o := range allObjects(t, repo2) {
			if o.typ == packfile.Blob && len(o.data) == 300_000 {
				return o.data
			}
		}
		return nil
	}())
	if _, _, err := s2.Read(context.Background(), bigBlob, 299_999); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("loose max below size: %v", err)
	}
}
