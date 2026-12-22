package gitproto_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto"
)

// TestNativePackCommitGraph: the pack written with the repository's commit-graph
// is the pack written without it, and a graph that is not consistent changes
// nothing (it is ignored, the commits are read from the object store).
func TestNativePackCommitGraph(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	git(t, f.Bare, "commit-graph", "write", "--reachable")
	graph := filepath.Join(f.Bare, "objects", "info", "commit-graph")
	if _, err := os.Stat(graph); err != nil {
		t.Fatal(err)
	}
	reqs := map[string]gitproto.PackRequest{
		"full":   {Wants: []string{f.Main, f.Topic}, OfsDelta: true},
		"common": {Wants: []string{f.Main, f.Topic}, Common: []string{git(t, f.Bare, "rev-parse", f.Main+"~1")}, OfsDelta: true},
	}
	write := func(req gitproto.PackRequest, noGraph bool) []byte {
		t.Helper()
		g := f.repo()
		g.Git = noGit(t)
		g.NoCommitGraph = noGraph
		pack, err := npWrite(g, req)
		if err != nil {
			t.Fatal(err)
		}
		return pack
	}
	for name, req := range reqs {
		want := write(req, true)
		if got := write(req, false); !bytes.Equal(got, want) {
			t.Errorf("%s: with the graph the pack differs (%d bytes, %d without)", name, len(got), len(want))
		}
	}
	// core.commitGraph=false: git does not read the graph, and neither does the
	// native writer; the pack is the same (TestCommitGraphDisabled checks the switch).
	git(t, f.Bare, "config", "core.commitGraph", "false")
	for name, req := range reqs {
		want := write(req, true)
		if got := write(req, false); !bytes.Equal(got, want) {
			t.Errorf("%s: with core.commitGraph=false the pack differs", name)
		}
	}
	git(t, f.Bare, "config", "--unset", "core.commitGraph")
	// The graph is damaged: the trailer no longer matches.
	orig, err := os.ReadFile(graph)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(graph, 0o644); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), orig...)
	bad[len(bad)/2] ^= 0xff
	if err := os.WriteFile(graph, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, req := range reqs {
		want := write(req, true)
		if got := write(req, false); !bytes.Equal(got, want) {
			t.Errorf("%s: with a damaged graph the pack differs", name)
		}
	}
}
