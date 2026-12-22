package commitgraph

// Every refusal of the reader has a test that reaches it alone: a corruption is
// built so that no other check refuses it first, and the test names the refusal
// it expects by its message (a refusal removed would leave the corruption
// accepted, or refused by another check with another message). A panic is a
// failure of the test, not a refusal.

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

type chunk struct {
	id   uint32
	data []byte
}

// chunksOf splits a graph file into its chunks.
func chunksOf(t testing.TB, data []byte) (cs []chunk, nbase byte) {
	t.Helper()
	body := data[:len(data)-hashLen]
	for i := 0; i < int(data[6]); i++ {
		e := data[headerLen+i*chunkLen:]
		lo := binary.BigEndian.Uint64(e[4:])
		hi := binary.BigEndian.Uint64(e[chunkLen+4:])
		cs = append(cs, chunk{binary.BigEndian.Uint32(e), bytes.Clone(body[lo:hi])})
	}
	return cs, data[7]
}

// build writes a sealed graph file of the chunks, in order.
func build(cs []chunk, nbase byte) []byte {
	tableEnd := headerLen + (len(cs)+1)*chunkLen
	out := make([]byte, tableEnd)
	copy(out, "CGPH")
	out[4], out[5], out[6], out[7] = 1, 1, byte(len(cs)), nbase
	off := tableEnd
	for i, c := range cs {
		e := out[headerLen+i*chunkLen:]
		binary.BigEndian.PutUint32(e, c.id)
		binary.BigEndian.PutUint64(e[4:], uint64(off))
		off += len(c.data)
	}
	binary.BigEndian.PutUint64(out[headerLen+len(cs)*chunkLen+4:], uint64(off))
	for _, c := range cs {
		out = append(out, c.data...)
	}
	out = append(out, make([]byte, hashLen)...)
	return reseal(out)
}

func find(t testing.TB, cs []chunk, id uint32) *chunk {
	t.Helper()
	for i := range cs {
		if cs[i].id == id {
			return &cs[i]
		}
	}
	t.Fatalf("no chunk %08x", id)
	return nil
}

func without(cs []chunk, id uint32) (out []chunk) {
	for _, c := range cs {
		if c.id != id {
			out = append(out, c)
		}
	}
	return out
}

func cloneChunks(cs []chunk) []chunk {
	out := make([]chunk, len(cs))
	for i, c := range cs {
		out[i] = chunk{c.id, bytes.Clone(c.data)}
	}
	return out
}

func put32(b []byte, v uint32) { binary.BigEndian.PutUint32(b, v) }

// synth is a graph of the given ids (ascending) and parent words, with an
// optional EDGE chunk, whose fanout is right.
func synth(ids []packfile.ID, par [][2]uint32, edge []uint32) []chunk {
	fan := make([]byte, 256*4)
	var counts [256]uint32
	for _, id := range ids {
		counts[id[0]]++
	}
	run := uint32(0)
	for b := 0; b < 256; b++ {
		run += counts[b]
		put32(fan[4*b:], run)
	}
	var oidl, cdat []byte
	for i, id := range ids {
		oidl = append(oidl, id[:]...)
		c := make([]byte, cdatStride)
		put32(c[hashLen:], par[i][0])
		put32(c[hashLen+4:], par[i][1])
		cdat = append(cdat, c...)
	}
	cs := []chunk{{chunkOIDF, fan}, {chunkOIDL, oidl}, {chunkCDAT, cdat}}
	if len(edge) > 0 {
		e := make([]byte, 4*len(edge))
		for i, v := range edge {
			put32(e[4*i:], v)
		}
		cs = append(cs, chunk{chunkEDGE, e})
	}
	return cs
}

// refuses checks that parseLayer refuses the data with an ErrInvalid whose
// message holds want.
func refuses(t *testing.T, name string, data []byte, bases [][]byte, want string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: crashed instead of refusing: %v", name, r)
		}
	}()
	_, _, err := parseLayer(data, bases)
	switch {
	case !errors.Is(err, ErrInvalid):
		t.Errorf("%s: accepted or not an ErrInvalid: %v", name, err)
	case !strings.Contains(err.Error(), want):
		t.Errorf("%s: refused for another reason than %q: %v", name, want, err)
	}
}

// openSafe is Open, with a panic reported as a failure.
func openSafe(t *testing.T, obj string, max int64) (g *Graph, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("Open crashed instead of refusing: %v", r)
			err = errors.New("crashed")
		}
	}()
	return Open(obj, max)
}

func refusesOpen(t *testing.T, name, obj string, max int64, want string) {
	t.Helper()
	g, err := openSafe(t, obj, max)
	switch {
	case g != nil || err == nil:
		t.Errorf("%s: a graph was opened (%v)", name, err)
	case !errors.Is(err, ErrInvalid):
		t.Errorf("%s: not an ErrInvalid: %v", name, err)
	case !strings.Contains(err.Error(), want):
		t.Errorf("%s: refused for another reason than %q: %v", name, want, err)
	}
}

func rewrite(t *testing.T, path string, data []byte) {
	t.Helper()
	os.Remove(path) // git writes its files read-only
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func id2(a, b byte) packfile.ID { return packfile.ID{a, b} }

func TestSynthLayer(t *testing.T) {
	cs := synth([]packfile.ID{id2(1, 3), id2(1, 5), id2(2, 0)},
		[][2]uint32{{noParent, noParent}, {0, noParent}, {0, 1}}, nil)
	l, _, err := parseLayer(build(cs, 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	g := &Graph{layers: []*layer{l}, total: l.n}
	c, ok := g.Lookup(id2(2, 0))
	if !ok || len(c.Parents) != 2 || c.Parents[0] != id2(1, 3) || c.Parents[1] != id2(1, 5) {
		t.Fatalf("%+v %v", c, ok)
	}
	// A third, edge-listed parent.
	cs = synth([]packfile.ID{id2(1, 0), id2(2, 0), id2(3, 0)},
		[][2]uint32{{noParent, noParent}, {noParent, noParent}, {0, edgeMarker}}, []uint32{1, edgeMarker | 0})
	l, _, err = parseLayer(build(cs, 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	g = &Graph{layers: []*layer{l}, total: l.n}
	if c, _ := g.Lookup(id2(3, 0)); len(c.Parents) != 3 || c.Parents[1] != id2(2, 0) || c.Parents[2] != id2(1, 0) {
		t.Fatalf("%+v", c)
	}
}

func TestOpenNoGraph(t *testing.T) {
	obj := t.TempDir()
	g, err := openSafe(t, obj, 1<<20)
	if g != nil || err != nil {
		t.Fatalf("no graph must be (nil, nil): %v %v", g, err)
	}
}

func TestLookupUnknown(t *testing.T) {
	dir := repoWithGraph(t, true)
	g, err := openSafe(t, filepath.Join(dir, ".git", "objects"), 1<<20)
	if err != nil || g == nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("Lookup of an unknown id crashed instead of answering false: %v", r)
			}
		}()
		for _, id := range []packfile.ID{{}, {1}, {0xff, 0xff}} {
			if c, ok := g.Lookup(id); ok {
				t.Errorf("%s was found: %+v", id, c)
			}
		}
	}()
}

func TestLayerRefusals(t *testing.T) {
	dir := repoWithGraph(t, false)
	orig, err := os.ReadFile(filepath.Join(dir, ".git", "objects", "info", "commit-graph"))
	if err != nil {
		t.Fatal(err)
	}
	cs0, nbase := chunksOf(t, orig)
	if _, _, err := parseLayer(build(cs0, nbase), nil); err != nil {
		t.Fatalf("the rebuilt graph: %v", err)
	}
	edit := func(f func(cs []chunk) []chunk) []byte {
		return build(f(cloneChunks(cs0)), nbase)
	}

	// The trailer: a byte of the commit data, which no other check reads.
	b := bytes.Clone(orig)
	cdatAt := int(binary.BigEndian.Uint64(orig[headerLen+2*chunkLen+4:]))
	for i := 0; i < int(orig[6]); i++ {
		if binary.BigEndian.Uint32(orig[headerLen+i*chunkLen:]) == chunkCDAT {
			cdatAt = int(binary.BigEndian.Uint64(orig[headerLen+i*chunkLen+4:]))
		}
	}
	b[cdatAt+hashLen+8+7] ^= 1
	refuses(t, "checksum", b, nil, "trailer")

	// The header, each byte alone, the file resealed so the checksum holds.
	for _, h := range []struct {
		name string
		at   int
		want string
	}{{"magic", 0, "version 1 commit-graph"}, {"version", 4, "version 1 commit-graph"}, {"hash version", 5, "not SHA-1"}} {
		b := bytes.Clone(orig)
		b[h.at] ^= 2
		refuses(t, h.name, reseal(b), nil, h.want)
	}

	// Cut short, at every length: no panic, and a refusal.
	for n := 0; n < len(orig); n += len(orig)/131 + 1 {
		refuses(t, "cut", orig[:n], nil, "")
	}

	refuses(t, "bases in the file, none in the chain", build(cs0, 1), nil, "base graphs")
	refuses(t, "bases in the chain, none in the file", orig, [][]byte{make([]byte, hashLen)}, "base graphs")

	cut := bytes.Clone(orig)
	cut[6] = 255 // a table that does not fit
	refuses(t, "table cut short", reseal(cut), nil, "out of order")
	off := bytes.Clone(orig)
	binary.BigEndian.PutUint64(off[headerLen+4:], 1<<40)
	refuses(t, "offset past the end", reseal(off), nil, "out of order")
	back := bytes.Clone(orig)
	binary.BigEndian.PutUint64(back[headerLen+chunkLen+4:], uint64(headerLen))
	refuses(t, "offset before the table", reseal(back), nil, "out of order")

	refuses(t, "chunk twice", edit(func(cs []chunk) []chunk { return append(cs, chunk{chunkOIDF, nil}) }), nil, "twice")
	refuses(t, "terminator id inside the table", edit(func(cs []chunk) []chunk {
		return append(cs[:1:1], append([]chunk{{0, nil}}, cs[1:]...)...)
	}), nil, "terminator's id")
	noTerm := bytes.Clone(orig)
	noTerm[headerLen+int(orig[6])*chunkLen+3] = 1
	refuses(t, "no terminator", reseal(noTerm), nil, "no terminator")

	refuses(t, "no fanout", edit(func(cs []chunk) []chunk { return without(cs, chunkOIDF) }), nil, "fanout of")
	refuses(t, "short fanout", edit(func(cs []chunk) []chunk {
		f := find(t, cs, chunkOIDF)
		f.data = f.data[:len(f.data)-4]
		return cs
	}), nil, "fanout of")
	refuses(t, "fanout decreases", edit(func(cs []chunk) []chunk {
		put32(find(t, cs, chunkOIDF).data, 1<<31)
		return cs
	}), nil, "decreases")
	refuses(t, "ids missing", edit(func(cs []chunk) []chunk {
		o := find(t, cs, chunkOIDL)
		o.data = append(o.data, 1, 2, 3)
		return cs
	}), nil, "does not hold")
	refuses(t, "commit data short", edit(func(cs []chunk) []chunk {
		c := find(t, cs, chunkCDAT)
		c.data = c.data[:len(c.data)-4]
		return cs
	}), nil, "does not hold")

	// A layer over the format's bound.
	defer func(v uint32) { maxCommits = v }(maxCommits)
	l, _, err := parseLayer(orig, nil)
	if err != nil {
		t.Fatal(err)
	}
	maxCommits = l.n - 1
	refuses(t, "over the commit bound", orig, nil, "over the bound")
	maxCommits = l.n
	if _, _, err := parseLayer(orig, nil); err != nil {
		t.Errorf("a layer at the bound: %v", err)
	}
	maxCommits = 1<<30 + 1<<29 + 1<<28 - 1

	// Ids and fanout, on graphs that hold nothing else wrong.
	refuses(t, "ids not ascending", build(synth([]packfile.ID{id2(1, 5), id2(1, 3)},
		[][2]uint32{{noParent, noParent}, {noParent, noParent}}, nil), 0), nil, "strictly ascending")
	refuses(t, "ids repeated", build(synth([]packfile.ID{id2(1, 5), id2(1, 5)},
		[][2]uint32{{noParent, noParent}, {noParent, noParent}}, nil), 0), nil, "strictly ascending")
	wrong := synth([]packfile.ID{id2(1, 0), id2(2, 0)}, [][2]uint32{{noParent, noParent}, {noParent, noParent}}, nil)
	put32(wrong[0].data[4*1:], 0) // the first id is not in the bucket of its first byte
	refuses(t, "id outside its fanout", build(wrong, 0), nil, "outside the fanout")
	late := synth([]packfile.ID{id2(1, 0), id2(2, 0)}, [][2]uint32{{noParent, noParent}, {noParent, noParent}}, nil)
	put32(late[0].data[4*2:], 1) // the second id is past the bucket of its first byte
	put32(late[0].data[4*3:], 2)
	refuses(t, "id past its fanout", build(late, 0), nil, "outside the fanout")

	// Edges.
	two := []packfile.ID{id2(1, 0), id2(2, 0), id2(3, 0)}
	none := [][2]uint32{{noParent, noParent}, {noParent, noParent}, {noParent, noParent}}
	odd := synth(two, none, []uint32{0})
	find(t, odd, chunkEDGE).data = []byte{0, 0, 0x80, 0, 0, 0}
	refuses(t, "edge chunk of 6 bytes", build(odd, 0), nil, "edge chunk of")
	refuses(t, "edge names a commit out of the graph", build(synth(two, none, []uint32{edgeMarker | 1<<29}), 0), nil, "an edge names")
	refuses(t, "last edge open", build(synth(two, none, []uint32{1}), 0), nil, "does not end a list")

	// Parents.
	par := func(i int, p1, p2 uint32, edge []uint32) []chunk {
		p := append([][2]uint32(nil), none...)
		p[i] = [2]uint32{p1, p2}
		return synth(two, p, edge)
	}
	refuses(t, "first parent out of the graph", build(par(1, 1<<29, noParent, nil), 0), nil, "a parent is out of the graph")
	refuses(t, "second parent out of the graph", build(par(2, 0, 1<<29, nil), 0), nil, "a parent is out of the graph")
	refuses(t, "second parent without a first", build(par(2, noParent, 0, nil), 0), nil, "second parent without")
	refuses(t, "edge list without a first parent", build(par(2, noParent, edgeMarker, []uint32{edgeMarker}), 0), nil, "second parent without")
	refuses(t, "edge index out of the chunk", build(par(2, 0, edgeMarker|5, []uint32{edgeMarker}), 0), nil, "edge index")

	// The base list of a layer above others.
	bases := [][]byte{bytes.Repeat([]byte{7}, hashLen)}
	withBase := func(list []byte) []byte {
		return build(append(synth(two, none, nil), chunk{chunkBASE, list}), 1)
	}
	if _, _, err := parseLayer(withBase(bases[0]), bases); err != nil {
		t.Fatalf("a layer with its base list: %v", err)
	}
	refuses(t, "base list too long", withBase(append(bytes.Clone(bases[0]), 7)), bases, "base list of")
	refuses(t, "no base list", build(synth(two, none, nil), 1), bases, "base list of")
	refuses(t, "base is another", withBase(bytes.Repeat([]byte{8}, hashLen)), bases, "not the chain's")

	// Documentation/technical/commit-graph.adoc ("File Layout", git v2.56.1):
	// a layer holds the hashes of ALL the layers below it, lowest first.
	b0, b1 := bytes.Repeat([]byte{7}, hashLen), bytes.Repeat([]byte{9}, hashLen)
	two2 := [][]byte{b0, b1}
	layer3 := func(list []byte) []byte {
		return build(append(synth(two, none, nil), chunk{chunkBASE, list}), 2)
	}
	if _, _, err := parseLayer(layer3(append(bytes.Clone(b0), b1...)), two2); err != nil {
		t.Fatalf("a layer with two bases in order: %v", err)
	}
	refuses(t, "bases in the wrong order", layer3(append(bytes.Clone(b1), b0...)), two2, "not the chain's")
	refuses(t, "only the nearest base listed", layer3(b1), two2, "base list of")
}

func chainOf(t *testing.T, obj string) (path string, names []string) {
	t.Helper()
	path = filepath.Join(obj, "info", "commit-graphs", "commit-graph-chain")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, strings.Fields(string(b))
}

func layerPath(obj, name string) string {
	return filepath.Join(obj, "info", "commit-graphs", "graph-"+name+".graph")
}

func TestOpenRefusals(t *testing.T) {
	// A single graph.
	dir := repoWithGraph(t, false)
	obj := filepath.Join(dir, ".git", "objects")
	single := filepath.Join(obj, "info", "commit-graph")
	orig, err := os.ReadFile(single)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := openSafe(t, obj, int64(len(orig))); err != nil || g == nil {
		t.Fatalf("a graph of exactly the bound: %v", err)
	}
	refusesOpen(t, "one byte over the bound", obj, int64(len(orig))-1, "size bound")
	refusesOpen(t, "a negative bound", obj, -1, "size bound")

	bad := bytes.Clone(orig)
	bad[len(bad)/2] ^= 1
	rewrite(t, single, bad)
	refusesOpen(t, "a corrupt graph", obj, 1<<20, "trailer")
	os.Remove(single)
	if err := os.Mkdir(single, 0o755); err != nil {
		t.Fatal(err)
	}
	refusesOpen(t, "the graph is a directory", obj, 1<<20, "not a regular file")
	os.Remove(single)
	rewrite(t, single, orig)

	// A chain that is not a regular file is not a reason to read the single graph.
	chainDir := filepath.Join(obj, "info", "commit-graphs", "commit-graph-chain")
	if err := os.MkdirAll(chainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	refusesOpen(t, "the chain is a directory", obj, 1<<20, "not a regular file")

	// A chain of layers.
	dir = repoWithGraph(t, true)
	obj = filepath.Join(dir, ".git", "objects")
	chainPath, names := chainOf(t, obj)
	if len(names) < 2 {
		t.Fatalf("a chain of %d layer(s)", len(names))
	}
	chain := func(lines ...string) { rewrite(t, chainPath, []byte(strings.Join(lines, "\n")+"\n")) }
	g, err := openSafe(t, obj, 1<<20)
	if err != nil || g == nil {
		t.Fatal(err)
	}
	total := int64(0)
	for _, n := range names {
		st, err := os.Stat(layerPath(obj, n))
		if err != nil {
			t.Fatal(err)
		}
		total += st.Size()
	}
	if _, err := openSafe(t, obj, total); err != nil {
		t.Errorf("a chain of exactly the bound: %v", err)
	}
	refusesOpen(t, "a chain one byte over the bound", obj, total-1, "size bound")

	// Chain lines.
	chain(strings.Repeat("0", 42))
	refusesOpen(t, "a line of 42 characters", obj, 1<<20, "chain line of")
	chain(strings.Repeat("0", 38))
	refusesOpen(t, "a line of 38 characters", obj, 1<<20, "chain line of")
	chain(strings.Repeat("zz", 20))
	refusesOpen(t, "a line that is not hexadecimal", obj, 1<<20, "not hexadecimal")
	chain()
	refusesOpen(t, "an empty chain", obj, 1<<20, "chain of 0")
	long := make([]string, 65)
	for i := range long {
		long[i] = names[0]
	}
	chain(long...)
	refusesOpen(t, "a chain of 65", obj, 1<<20, "chain of 65")
	chain(strings.Repeat("0", 40))
	if _, err := openSafe(t, obj, 1<<20); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a layer that is not there: %v", err)
	}

	// A layer under another name.
	first, err := os.ReadFile(layerPath(obj, names[0]))
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("1", 40)
	rewrite(t, layerPath(obj, other), first)
	chain(other)
	refusesOpen(t, "a layer under another name", obj, 1<<20, "name says")

	// A corrupt layer, under its own name.
	bad = bytes.Clone(first)
	bad[len(bad)/3] ^= 1
	rewrite(t, layerPath(obj, names[0]), bad)
	chain(names[0])
	refusesOpen(t, "a corrupt layer", obj, 1<<20, "trailer")
	rewrite(t, layerPath(obj, names[0]), first)

	// A parent out of the chain, in a layer above the first: only the chain knows
	// how many commits it holds.
	top := names[len(names)-1]
	data, err := os.ReadFile(layerPath(obj, top))
	if err != nil {
		t.Fatal(err)
	}
	cs, nbase := chunksOf(t, data)
	cd := find(t, cs, chunkCDAT)
	done := false
	for i := 0; i+cdatStride <= len(cd.data) && !done; i += cdatStride {
		if p := cd.data[i+hashLen:]; binary.BigEndian.Uint32(p) != noParent {
			put32(p, 1<<29)
			done = true
		}
	}
	if !done {
		t.Fatal("no commit with a parent in the top layer")
	}
	nd := build(cs, nbase)
	newName := hex.EncodeToString(nd[len(nd)-hashLen:])
	rewrite(t, layerPath(obj, newName), nd)
	chain(append(append([]string(nil), names[:len(names)-1]...), newName)...)
	refusesOpen(t, "a parent out of the chain", obj, 1<<20, "a parent is out of the graph")

	// More commits than the bound, though no layer holds more.
	chain(names...)
	defer func(v uint32) { maxCommits = v }(maxCommits)
	maxCommits = g.layers[0].n
	refusesOpen(t, "more commits than the bound", obj, 1<<20, "more than")
	maxCommits = g.total
	if _, err := openSafe(t, obj, 1<<20); err != nil {
		t.Errorf("a chain at the bound: %v", err)
	}
}
