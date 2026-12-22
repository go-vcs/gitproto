package commitgraph

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// parseSafe is parseLayer with a crash turned into an ordinary failure.
func parseSafe(t *testing.T, data []byte) (l *layer, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("parseLayer crashed instead of answering: %v", r)
		}
	}()
	l, _, err = parseLayer(data, nil)
	return l, err
}

// A commit whose second parent points at an EDGE list as long as the whole
// chunk, and whose first parent is itself, once made one Lookup allocate 26
// times the file. The layer is refused, before any Lookup, and parsing it
// allocates little: a bomb asserts a refusal, under a memory limit.
func TestEdgeListBombIsRefused(t *testing.T) {
	const m = 1 << 20
	edge := make([]uint32, m)
	edge[m-1] = edgeMarker
	data := build(synth([]packfile.ID{id2(1, 0)}, [][2]uint32{{0, edgeMarker}}, edge), 0)
	old := debug.SetMemoryLimit(128 << 20)
	defer debug.SetMemoryLimit(old)
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	l, err := parseSafe(t, data)
	runtime.ReadMemStats(&b)
	if err == nil || l != nil {
		t.Fatalf("a commit with %d parents and itself as the first was accepted", m)
	}
	if grew := b.TotalAlloc - a.TotalAlloc; grew > 16<<20 {
		t.Errorf("refusing the layer allocated %d bytes for a %d-byte file", grew, len(data))
	}
}

// The octopus bound: MaxParents is allowed, one more is refused; a commit that
// names itself, as any parent, is refused.
func TestParentBounds(t *testing.T) {
	list := func(n int) []uint32 { // n EDGE entries, the parents after the first
		e := make([]uint32, n)
		for i := range e {
			e[i] = 1
		}
		e[len(e)-1] |= edgeMarker
		return e
	}
	ids := []packfile.ID{id2(1, 0), id2(2, 0)}
	for _, tc := range []struct {
		name    string
		parents [][2]uint32
		edge    []uint32
		ok      bool
	}{
		{"max parents", [][2]uint32{{1, edgeMarker}, {noParent, noParent}}, list(MaxParents - 1), true},
		{"one more", [][2]uint32{{1, edgeMarker}, {noParent, noParent}}, list(MaxParents), false},
		{"first parent is itself", [][2]uint32{{0, noParent}, {noParent, noParent}}, nil, false},
		{"second parent is itself", [][2]uint32{{1, 0}, {noParent, noParent}}, nil, false},
		{"edge entry is itself", [][2]uint32{{1, edgeMarker}, {noParent, noParent}}, []uint32{0 | edgeMarker}, false},
		{"plain parent", [][2]uint32{{1, noParent}, {noParent, noParent}}, nil, true},
	} {
		_, err := parseSafe(t, build(synth(ids, tc.parents, tc.edge), 0))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want accepted = %v", tc.name, err, tc.ok)
		}
	}
}

// readLimited with the extreme bound used to wrap max+1 to a negative limit.
func TestReadLimitedExtremeBounds(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		max int64
		ok  bool
	}{
		{math.MinInt64, false}, {-1, false}, {0, false}, {4, false}, {5, true},
		{math.MaxInt64 - 1, true}, {math.MaxInt64, true},
	} {
		d, err := readLimited(p, tc.max)
		if (err == nil) != tc.ok || (err == nil && string(d) != "hello") {
			t.Errorf("readLimited(max=%d) = %q, %v; want accepted = %v", tc.max, d, err, tc.ok)
		}
	}
}
