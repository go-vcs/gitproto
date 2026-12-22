package commitgraph

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// These tests hold guards of parseLayer whose removal would otherwise only
// crash the reader: each one names a case where the guard's absence gives a
// WRONG ANSWER (another refusal, or an acceptance), so a mutant is caught by an
// assertion and not by luck. The file sorts first, so that its assertions are
// printed before any later test could crash.

// TestShortFileIsRefusedAsTooShort: a sealed file with a header and no table
// entry, of every length below the least a graph holds.
func TestShortFileIsRefusedAsTooShort(t *testing.T) {
	for pad := 0; pad < chunkLen; pad++ {
		body := append([]byte{'C', 'G', 'P', 'H', 1, 1, 0, 0}, make([]byte, pad)...)
		sum := sha1.Sum(body)
		refuses(t, "short sealed file", append(body, sum[:]...), nil, "too short")
	}
}

// TestChunkOffsetsPastTheBodyOrBeforeTheTable: offsets that a slice would
// accept (inside the file, or at the first entry) yet are not a chunk's.
func TestChunkOffsetsPastTheBodyOrBeforeTheTable(t *testing.T) {
	dir := repoWithGraph(t, false)
	orig, err := os.ReadFile(filepath.Join(dir, ".git", "objects", "info", "commit-graph"))
	if err != nil {
		t.Fatal(err)
	}
	last := bytes.Clone(orig) // the terminator's offset, one byte into the trailer
	binary.BigEndian.PutUint64(last[headerLen+int(orig[6])*chunkLen+4:], uint64(len(orig)-hashLen+1))
	refuses(t, "end inside the trailer", reseal(last), nil, "out of order")
	first := bytes.Clone(orig) // the first chunk starting inside the table
	binary.BigEndian.PutUint64(first[headerLen+4:], uint64(headerLen))
	refuses(t, "first chunk inside the table", reseal(first), nil, "out of order")
}

// TestNoEdgeChunkIsAccepted: a graph with no EDGE chunk is a graph.
func TestNoEdgeChunkIsAccepted(t *testing.T) {
	cs := synth([]packfile.ID{id2(1, 0), id2(2, 0)}, [][2]uint32{{noParent, noParent}, {0, noParent}}, nil)
	defer func() {
		if recover() != nil {
			t.Errorf("a graph without edges crashed instead of answering")
		}
	}()
	l, _, err := parseLayer(build(cs, 0), nil)
	if err != nil || l == nil || len(l.edge) != 0 {
		t.Errorf("a graph without edges was not accepted: %v", err)
	}
}

// TestLookupUnknown: an id the graph does not hold is answered false.
func TestLookupUnknown(t *testing.T) {
	dir := repoWithGraph(t, true)
	g, err := openSafe(t, filepath.Join(dir, ".git", "objects"), 1<<20)
	if err != nil || g == nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() != nil {
				t.Errorf("Lookup of an unknown id crashed instead of answering false")
			}
		}()
		for _, id := range []packfile.ID{{}, {1}, {0xff, 0xff}} {
			if c, ok := g.Lookup(id); ok {
				t.Errorf("%s was found: %+v", id, c)
			}
		}
	}()
}

// TestEdgeListsAreChecked: an edge list that does not end, and an edge index
// past the chunk, are refused before anything walks them.
func TestEdgeListsAreChecked(t *testing.T) {
	two := []packfile.ID{id2(1, 0), id2(2, 0), id2(3, 0)}
	none := [][2]uint32{{noParent, noParent}, {noParent, noParent}, {noParent, noParent}}
	refuses(t, "last edge open", build(synth(two, none, []uint32{1}), 0), nil, "does not end a list")
	par := append([][2]uint32(nil), none...)
	par[2] = [2]uint32{0, edgeMarker | 5}
	refuses(t, "edge index out of the chunk", build(synth(two, par, []uint32{edgeMarker}), 0), nil, "edge index")
	par[2] = [2]uint32{0, edgeMarker | 1}
	refuses(t, "edge index one past the chunk", build(synth(two, par, []uint32{edgeMarker}), 0), nil, "edge index")
	par[2] = [2]uint32{0, edgeMarker | 1}
	refuses(t, "list runs on to the end", build(synth(two, par, []uint32{edgeMarker | 1, 1}), 0), nil, "does not end a list")
}
