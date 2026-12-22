package gitproto_test

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
)

// graphFixture is a fixture repacked, with a commit-graph written by git.
func graphFixture(t *testing.T) (*fixture, string, []byte) {
	t.Helper()
	f := newFixture(t)
	npRepack(t, f)
	git(t, f.Bare, "commit-graph", "write", "--reachable")
	graph := filepath.Join(f.Bare, "objects", "info", "commit-graph")
	orig, err := os.ReadFile(graph)
	if err != nil {
		t.Fatal(err)
	}
	return f, graph, orig
}

func rewriteGraph(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writePack(t *testing.T, f *fixture, g *gitproto.GitRepo, noGraph bool) []byte {
	t.Helper()
	g.Git = noGit(t)
	g.NoCommitGraph = noGraph
	pack, err := npWrite(g, gitproto.PackRequest{Wants: []string{f.Main}, OfsDelta: true})
	if err != nil {
		t.Fatalf("noGraph=%v: %v", noGraph, err)
	}
	return pack
}

// A graph that is consistent (its checksum, its positions) but lies about the
// commit a client wants: it gives it the tree of its parent and no parents,
// which, taken at its word, omits every object the commit's history holds. The
// pack must be the one written from the objects, and not a shorter one.
func TestForgedCommitGraphDoesNotOmitObjects(t *testing.T) {
	f, graph, orig := graphFixture(t)
	off := map[string]int{}
	for i := 0; i <= int(orig[6]); i++ {
		e := orig[8+12*i:]
		off[string(e[:4])] = int(binary.BigEndian.Uint64(e[4:]))
	}
	main, _ := hex.DecodeString(f.Main)
	n := int(binary.BigEndian.Uint32(orig[off["OIDF"]+255*4:]))
	pos := -1
	for i := 0; i < n; i++ {
		if bytes.Equal(orig[off["OIDL"]+20*i:off["OIDL"]+20*i+20], main) {
			pos = i
		}
	}
	if pos < 0 {
		t.Fatal("the wanted commit is not in the graph")
	}
	oldTree, _ := hex.DecodeString(strings.TrimSpace(git(t, f.Bare, "rev-parse", f.Main+"~1^{tree}")))
	bad := append([]byte(nil), orig...)
	rec := bad[off["CDAT"]+36*pos:]
	copy(rec[:20], oldTree)
	binary.BigEndian.PutUint32(rec[20:], 0x70000000) // no first parent
	binary.BigEndian.PutUint32(rec[24:], 0x70000000)
	sum := sha1.Sum(bad[:len(bad)-20])
	copy(bad[len(bad)-20:], sum[:])
	rewriteGraph(t, graph, bad)

	g := f.repo()
	want := writePack(t, f, f.repo(), true)
	got := writePack(t, f, g, false)
	if !bytes.Equal(want, got) {
		t.Errorf("a forged commit-graph changed the pack: %d objects instead of %d",
			binary.BigEndian.Uint32(got[8:12]), binary.BigEndian.Uint32(want[8:12]))
	}
}

// A graph Open refuses is dropped, and the refusal is counted and kept.
func TestRefusedCommitGraphIsCounted(t *testing.T) {
	f, graph, orig := graphFixture(t)
	g := f.repo()
	writePack(t, f, g, false)
	if n, err := g.CommitGraphRefusals(); n != 0 || err != nil {
		t.Fatalf("a good graph was refused: %d, %v", n, err)
	}
	bad := append([]byte(nil), orig...)
	bad[len(bad)-1] ^= 0xff // the checksum
	rewriteGraph(t, graph, bad)
	g = f.repo()
	want := writePack(t, f, f.repo(), true)
	got := writePack(t, f, g, false)
	if !bytes.Equal(want, got) {
		t.Error("the pack changed when the graph was refused")
	}
	if n, err := g.CommitGraphRefusals(); n != 1 || err == nil {
		t.Errorf("CommitGraphRefusals = %d, %v; want 1 and a reason", n, err)
	}
}
