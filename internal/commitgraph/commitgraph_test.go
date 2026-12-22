package commitgraph

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// repoWithGraph builds a repository with merges (one octopus) and commit-graph
// layers, split (a chain of two or more) or not.
func repoWithGraph(t testing.TB, split bool) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	n := 0
	commit := func(msg string) {
		n++
		git(t, dir, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", msg,
			"--date", strconv.Itoa(1700000000+n*100)+" +0000")
	}
	commit("root")
	for _, b := range []string{"a", "b", "c", "d"} {
		git(t, dir, "checkout", "-q", "-b", b, "main")
		commit(b + "1")
		commit(b + "2")
	}
	git(t, dir, "checkout", "-q", "main")
	commit("m1")
	writeGraph(t, dir, split)
	// An octopus merge and a two-parent merge, in a later layer.
	git(t, dir, "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "octopus", "a", "b", "c")
	git(t, dir, "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "two", "d")
	commit("tip")
	writeGraph(t, dir, split)
	return dir
}

func writeGraph(t testing.TB, dir string, split bool) {
	args := []string{"commit-graph", "write", "--reachable"}
	if split {
		args = append(args, "--split=no-merge")
	}
	git(t, dir, args...)
}

func TestAgainstGit(t *testing.T) {
	for _, split := range []bool{false, true} {
		dir := repoWithGraph(t, split)
		git(t, dir, "commit-graph", "verify")
		g, err := Open(filepath.Join(dir, ".git", "objects"), 1<<20)
		if err != nil || g == nil {
			t.Fatalf("split=%v: Open: %v, %v", split, g, err)
		}
		if split && len(g.layers) < 2 {
			t.Fatalf("a split chain was expected, got %d layer(s)", len(g.layers))
		}
		lines := strings.Split(strings.TrimSpace(git(t, dir, "log", "--all", "--format=%H %T %ct %P")), "\n")
		octo := 0
		for _, ln := range lines {
			f := strings.Fields(ln)
			id, _ := packfile.ParseID(f[0])
			tree, _ := packfile.ParseID(f[1])
			when, _ := strconv.ParseInt(f[2], 10, 64)
			c, ok := g.Lookup(id)
			if !ok {
				t.Fatalf("split=%v: %s is not in the graph", split, f[0])
			}
			if c.Tree != tree || c.When != when || len(c.Parents) != len(f)-3 {
				t.Fatalf("split=%v: %s: got %+v, git says %v", split, f[0], c, f[1:])
			}
			for i, p := range f[3:] {
				if c.Parents[i].String() != p {
					t.Fatalf("split=%v: %s parent %d: %s, git says %s", split, f[0], i, c.Parents[i], p)
				}
			}
			if len(f)-3 > 2 {
				octo++
			}
		}
		if octo == 0 {
			t.Fatal("no octopus merge was tested")
		}
		if g.Len() != len(lines) {
			t.Fatalf("split=%v: %d commits in the graph, %d in the repository", split, g.Len(), len(lines))
		}
		if _, ok := g.Lookup(packfile.ID{1}); ok {
			t.Fatal("an unknown id was found")
		}
	}
}

func TestNoGraph(t *testing.T) {
	g, err := Open(t.TempDir(), 1<<20)
	if g != nil || err != nil {
		t.Fatalf("no graph: %v, %v", g, err)
	}
}

func TestSizeBound(t *testing.T) {
	dir := repoWithGraph(t, false)
	if _, err := Open(filepath.Join(dir, ".git", "objects"), 100); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a graph over the bound: %v", err)
	}
}

// reseal recomputes the trailer, so that a corruption is judged by the check it
// targets and not by the checksum.
func reseal(data []byte) []byte {
	sum := sha1.Sum(data[:len(data)-hashLen])
	copy(data[len(data)-hashLen:], sum[:])
	return data
}

func TestRefusals(t *testing.T) {
	dir := repoWithGraph(t, false)
	orig, err := os.ReadFile(filepath.Join(dir, ".git", "objects", "info", "commit-graph"))
	if err != nil {
		t.Fatal(err)
	}
	// Where the chunk data are: read the table.
	nch := int(orig[6])
	off := map[uint32]int{}
	for i := 0; i < nch; i++ {
		e := orig[headerLen+i*chunkLen:]
		off[binary.BigEndian.Uint32(e)] = int(binary.BigEndian.Uint64(e[4:]))
	}
	mut := func(name string, f func(b []byte)) {
		t.Helper()
		b := bytes.Clone(orig)
		f(b)
		reseal(b)
		if _, _, err := parseLayer(b, nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	if _, _, err := parseLayer(orig, nil); err != nil {
		t.Fatal(err)
	}
	// A bit flipped anywhere without the seal: the checksum.
	b := bytes.Clone(orig)
	b[len(b)/2] ^= 1
	if _, _, err := parseLayer(b, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("checksum: %v", err)
	}
	mut("signature", func(b []byte) { b[0] = 'X' })
	mut("version", func(b []byte) { b[4] = 2 })
	mut("hash", func(b []byte) { b[5] = 2 })
	mut("bases", func(b []byte) { b[7] = 1 })
	mut("chunk count", func(b []byte) { b[6] = 255 })
	mut("terminator", func(b []byte) { b[headerLen+nch*chunkLen] = 1 })
	mut("offset past the end", func(b []byte) { binary.BigEndian.PutUint64(b[headerLen+4:], 1<<40) })
	mut("fanout decreases", func(b []byte) { binary.BigEndian.PutUint32(b[off[chunkOIDF]:], 1<<31) })
	mut("fanout total", func(b []byte) { b[off[chunkOIDF]+4*255+3]++ })
	mut("ids out of order", func(b []byte) {
		o := off[chunkOIDL]
		copy(b[o:o+hashLen], b[o+hashLen:o+2*hashLen])
	})
	mut("parent out of the graph", func(b []byte) {
		for i := 0; ; i++ { // the first commit that has a parent
			d := off[chunkCDAT] + i*cdatStride + hashLen
			if binary.BigEndian.Uint32(b[d:]) != noParent {
				binary.BigEndian.PutUint32(b[d:], 1<<29)
				return
			}
		}
	})
	mut("edge out of the chunk", func(b []byte) {
		for i := 0; ; i++ { // the octopus merge
			d := off[chunkCDAT] + i*cdatStride + hashLen + 4
			if v := binary.BigEndian.Uint32(b[d:]); v&edgeMarker != 0 {
				binary.BigEndian.PutUint32(b[d:], edgeMarker|1<<20)
				return
			}
		}
	})
	mut("edge entry out of the graph", func(b []byte) {
		binary.BigEndian.PutUint32(b[off[chunkEDGE]:], 1<<29)
	})
	mut("last edge open", func(b []byte) {
		// The chunk after EDGE (or the terminator) starts where EDGE ends.
		end := int(binary.BigEndian.Uint64(b[headerLen+nch*chunkLen+4:]))
		for _, o := range off {
			if o > off[chunkEDGE] && o < end {
				end = o
			}
		}
		b[end-4] &^= 0x80
	})
	for n := 0; n < len(orig); n += len(orig)/97 + 1 {
		if _, _, err := parseLayer(orig[:n], nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("a graph cut to %d bytes: %v", n, err)
		}
	}
}

func TestChainRefusals(t *testing.T) {
	dir := repoWithGraph(t, true)
	obj := filepath.Join(dir, ".git", "objects")
	chainPath := filepath.Join(obj, "info", "commit-graphs", "commit-graph-chain")
	chain, err := os.ReadFile(chainPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(chainPath, 0o644); err != nil { // git writes it read-only
		t.Fatal(err)
	}
	lines := strings.Fields(string(chain))
	// The layers in the wrong order: the base list does not match.
	swapped := lines[1] + "\n" + lines[0] + "\n"
	if len(lines) > 2 {
		swapped += strings.Join(lines[2:], "\n") + "\n"
	}
	if err := os.WriteFile(chainPath, []byte(swapped), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(obj, 1<<20); !errors.Is(err, ErrInvalid) {
		t.Errorf("swapped chain: %v", err)
	}
	for _, bad := range []string{"zz\n", strings.Repeat("0", 40) + "\n", "", lines[0][:39] + "\n"} {
		os.WriteFile(chainPath, []byte(bad), 0o644)
		if g, err := Open(obj, 1<<20); err == nil && g != nil {
			t.Errorf("chain %q was accepted", bad)
		}
	}
	os.WriteFile(chainPath, chain, 0o644)
	if g, err := Open(obj, 1<<20); err != nil || g == nil {
		t.Fatalf("the restored chain: %v, %v", g, err)
	}
}

func FuzzParseLayer(f *testing.F) {
	for _, split := range []bool{false, true} {
		dir := repoWithGraph(f, split)
		obj := filepath.Join(dir, ".git", "objects", "info")
		paths, _ := filepath.Glob(filepath.Join(obj, "commit-graphs", "graph-*.graph"))
		paths = append(paths, filepath.Join(obj, "commit-graph"))
		for _, p := range paths {
			if b, err := os.ReadFile(p); err == nil {
				f.Add(b)
			}
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		// A fuzzer rarely finds the checksum: seal the input as well.
		for _, b := range [][]byte{data, sealed(data)} {
			l, _, err := parseLayer(b, nil)
			if err != nil {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("an error that is not ErrInvalid: %v", err)
				}
				continue
			}
			g := &Graph{layers: []*layer{l}, total: l.n}
			// Whatever was accepted is safe to look up, for every id it holds
			// and for ids it does not.
			for i := uint32(0); i < l.n; i++ {
				var id packfile.ID
				copy(id[:], l.oidl[int(i)*hashLen:])
				c, ok := g.Lookup(id)
				if !ok {
					t.Fatalf("id %d of the graph is not found", i)
				}
				if len(c.Parents) > MaxParents {
					t.Fatalf("%d parents, more than MaxParents (%d edges)", len(c.Parents), len(l.edge)/4)
				}
				for _, p := range c.Parents {
					if p == id {
						t.Fatalf("commit %d is its own parent", i)
					}
				}
			}
			g.Lookup(packfile.ID{0xff})
			g.Lookup(packfile.ID{})
		}
	})
}

func sealed(data []byte) []byte {
	if len(data) < hashLen {
		return data
	}
	return reseal(bytes.Clone(data))
}

// TestWriteSeedCorpus regenerates testdata/fuzz/FuzzParseLayer from graphs git
// writes: GITPROTO_WRITE_CORPUS=1 (it writes into the source tree, so it is
// off otherwise).
func TestWriteSeedCorpus(t *testing.T) {
	if os.Getenv("GITPROTO_WRITE_CORPUS") == "" {
		t.Skip("GITPROTO_WRITE_CORPUS is not set")
	}
	out := filepath.Join("testdata", "fuzz", "FuzzParseLayer")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, split := range []bool{false, true} {
		dir := repoWithGraph(t, split)
		info := filepath.Join(dir, ".git", "objects", "info")
		paths, _ := filepath.Glob(filepath.Join(info, "commit-graphs", "graph-*.graph"))
		paths = append(paths, filepath.Join(info, "commit-graph"))
		for _, p := range paths {
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			n++
			body := "go test fuzz v1\n[]byte(" + strconv.Quote(string(b)) + ")\n"
			if err := os.WriteFile(filepath.Join(out, "seed-"+strconv.Itoa(n)), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n == 0 {
		t.Fatal("no graph written")
	}
}
