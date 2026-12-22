// Package commitgraph reads git's commit-graph files (SHA-1 repositories): the
// root tree, the parents and the committer date of a commit, without inflating
// the commit.
//
// The format is gitformat-commit-graph(5) (git v2.56.1,
// Documentation/gitformat-commit-graph.adoc): a header, a chunk table, the
// chunks OIDF (fanout), OIDL (sorted ids), CDAT (tree, two parents, generation
// and date), EDGE (the parents past the second, optional) and BASE (the ids of
// the lower layers of a split chain), and a SHA-1 trailer of everything before.
// A split chain is objects/info/commit-graphs/commit-graph-chain, one graph id
// per line, lowest layer first; a parent position counts the commits of the
// lower layers first (Documentation/technical/commit-graph.adoc, "Commit-Graphs
// Chains / File Layout", git v2.56.1). Each layer above the first lists the ids
// of all the layers below it, in order, in its BASE chunk; Open checks that list
// against the chain file.
//
// Trust model: the same as git's. A graph is believed about the commits it
// holds; forging one needs write access to the repository, which is also what
// forging an object store takes. Open checks that the file is consistent, not
// that it is true: the whole file once (the trailer, the chunk table, the
// fanout, the order of the ids, every parent position, every edge, no commit
// its own parent, at most MaxParents parents) so that a lookup afterwards
// cannot index out of bounds or allocate without bound. A consistent but false
// graph is the caller's to check: the planner reads the commits it starts from
// and the ones that bound what the client has.
package commitgraph

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/packfile"
)

const (
	hashLen    = sha1.Size
	headerLen  = 8
	chunkLen   = 12
	cdatStride = hashLen + 16

	chunkOIDF = 0x4f494446 // "OIDF"
	chunkOIDL = 0x4f49444c // "OIDL"
	chunkCDAT = 0x43444154 // "CDAT"
	chunkEDGE = 0x45444745 // "EDGE"
	chunkBASE = 0x42415345 // "BASE"

	noParent   = 0x70000000
	edgeMarker = 0x80000000 // second parent: an index into EDGE; an EDGE entry: the last parent

	// maxChain bounds the layers of a chain. Git merges layers to keep a chain
	// short (about a dozen); a longer one is not read.
	maxChain = 64

	// MaxParents bounds the parents of one commit. Git sets no limit; the widest
	// octopus merges in practice have a few dozen parents (the Linux kernel's
	// record is 66). Lookup allocates a slice of the commit's parents, so the
	// bound is what keeps a few bytes of CDAT from naming an EDGE list as long as
	// the file: a graph with a wider commit is refused whole, and the commits are
	// read from the object store instead.
	MaxParents = 256
)

// maxCommits is the format's own bound: positions are below
// (1<<30)+(1<<29)+(1<<28). It is a variable only so that a test can lower it:
// the file size bound refuses a graph that large long before this does.
var maxCommits uint32 = 1<<30 + 1<<29 + 1<<28 - 1

// ErrInvalid is wrapped by every refusal of a graph that is not consistent.
var ErrInvalid = errors.New("commitgraph: invalid")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Graph is a commit-graph, a chain of layers. It is immutable and safe for
// concurrent use.
type Graph struct {
	layers []*layer // lowest first
	total  uint32
}

type layer struct {
	base   uint32 // commits in the layers below
	n      uint32
	fanout []byte // 256 * 4
	oidl   []byte // n * hashLen
	cdat   []byte // n * cdatStride
	edge   []byte // 4 * m, every entry checked; the last ends a list
}

// Len is the number of commits the graph holds.
func (g *Graph) Len() int { return int(g.total) }

// Commit is what the graph says of a commit.
type Commit struct {
	Tree    packfile.ID
	Parents []packfile.ID
	When    int64 // the committer's time, seconds since the epoch
}

// Open reads the commit-graph of an objects directory: the chain
// info/commit-graphs/commit-graph-chain when there is one, else
// info/commit-graph. It returns (nil, nil) when the repository has none, and an
// error wrapping ErrInvalid (or an I/O one) for a graph it does not trust. The
// files are read whole, at most maxBytes in all.
func Open(objectsDir string, maxBytes int64) (*Graph, error) {
	info := filepath.Join(objectsDir, "info")
	chain, err := readLimited(filepath.Join(info, "commit-graphs", "commit-graph-chain"), 64*(2*hashLen+2))
	if err == nil {
		return openChain(filepath.Join(info, "commit-graphs"), chain, maxBytes)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data, err := readLimited(filepath.Join(info, "commit-graph"), maxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l, _, err := parseLayer(data, nil)
	if err != nil {
		return nil, err
	}
	return &Graph{layers: []*layer{l}, total: l.n}, nil
}

func openChain(dir string, chain []byte, maxBytes int64) (*Graph, error) {
	var ids [][]byte
	for _, line := range bytes.Split(chain, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if len(line) != 2*hashLen {
			return nil, invalid("chain line of %d bytes", len(line))
		}
		var h [hashLen]byte
		if _, err := hex.Decode(h[:], line); err != nil {
			return nil, invalid("chain line is not hexadecimal")
		}
		ids = append(ids, h[:])
	}
	if len(ids) == 0 || len(ids) > maxChain {
		return nil, invalid("chain of %d layers", len(ids))
	}
	g := &Graph{}
	left := maxBytes
	for i, id := range ids {
		data, err := readLimited(filepath.Join(dir, "graph-"+hex.EncodeToString(id)+".graph"), left)
		if err != nil {
			return nil, err
		}
		left -= int64(len(data))
		l, sum, err := parseLayer(data, ids[:i])
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(sum, id) {
			return nil, invalid("layer %d is not the graph its name says", i)
		}
		if uint64(g.total)+uint64(l.n) > uint64(maxCommits) {
			return nil, invalid("more than %d commits", maxCommits)
		}
		l.base = g.total
		g.total += l.n
		g.layers = append(g.layers, l)
	}
	// Parent positions were checked against the layer's own base only after
	// base was known: check them now, against the whole chain.
	for _, l := range g.layers {
		if err := l.checkParents(l.base + l.n); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Seams for the two steps a test cannot otherwise reach: a path that changes
// between the stat and the open, and a stat of an open file that fails.
var (
	precheck   = nonblock.NotRegular
	statOpened = func(f *os.File) (fs.FileInfo, error) { return f.Stat() }
)

// readLimited reads a regular file of at most max bytes.
//
// The open never blocks: a FIFO planted where the graph is expected would
// otherwise hang the open itself (no writer), and the caller holds a lock. On
// platforms without O_NONBLOCK the path is stat'ed first and a file that is not
// regular is refused unopened (internal/nonblock, as gitrepo.go's openRegular).
func readLimited(path string, max int64) ([]byte, error) {
	// A path that cannot be stat'ed is left to the open below, which reports the
	// same error (a missing graph stays fs.ErrNotExist).
	if _, bad, _ := precheck(path); bad {
		return nil, invalid("%s is not a regular file (refused unopened)", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|nonblock.Flag, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// What was opened may not be what was stat'ed: decide on the handle.
	st, err := statOpened(f)
	if err != nil {
		return nil, invalid("%s: cannot stat the opened file: %v", path, err)
	}
	if !nonblock.IsRegular(st) {
		return nil, invalid("%s is not a regular file (after open)", path)
	}
	// max+1 lets one byte past the bound show; at MaxInt64 it would wrap.
	lim := max
	if lim < math.MaxInt64 {
		lim++
	}
	data, err := io.ReadAll(io.LimitReader(f, lim))
	if err != nil || int64(len(data)) > max {
		return nil, invalid("%s: unreadable or over the size bound", path)
	}
	return data, nil
}

// parseLayer checks one graph file: the trailer, the table of chunks, the
// fanout and the ids, the base list against bases (the ids of the layers
// below, lowest first). Parent positions are checked against the single layer
// when the graph stands alone (no chain), else by openChain. It returns the
// trailer, which is the graph's id.
func parseLayer(data []byte, bases [][]byte) (*layer, []byte, error) {
	if len(data) < headerLen+chunkLen+hashLen {
		return nil, nil, invalid("%d bytes is too short", len(data))
	}
	body, sum := data[:len(data)-hashLen], data[len(data)-hashLen:]
	if got := sha1.Sum(body); !bytes.Equal(got[:], sum) {
		return nil, nil, invalid("the trailer is not the checksum of the file")
	}
	if string(data[:4]) != "CGPH" || data[4] != 1 {
		return nil, nil, invalid("not a version 1 commit-graph")
	}
	if data[5] != 1 {
		return nil, nil, invalid("hash version %d is not SHA-1", data[5])
	}
	nchunks, nbase := int(data[6]), int(data[7])
	if nbase != len(bases) {
		return nil, nil, invalid("%d base graphs, the chain has %d below", nbase, len(bases))
	}
	// The table is cut short when its end is past the body: the first entry's
	// offset test below refuses it (an offset is at least tableEnd and at most
	// len(body)), and the data hold the header and one entry at least.
	tableEnd := headerLen + (nchunks+1)*chunkLen
	chunks := map[uint32][]byte{}
	prevOff := uint64(tableEnd)
	for i := 0; i <= nchunks; i++ {
		ent := data[headerLen+i*chunkLen:]
		id := binary.BigEndian.Uint32(ent)
		off := binary.BigEndian.Uint64(ent[4:])
		if off < prevOff || off > uint64(len(body)) {
			return nil, nil, invalid("chunk offset %d out of order or out of the file", off)
		}
		if i > 0 {
			pid := binary.BigEndian.Uint32(data[headerLen+(i-1)*chunkLen:])
			if _, dup := chunks[pid]; dup {
				return nil, nil, invalid("chunk %08x twice", pid)
			}
			chunks[pid] = body[prevOff:off]
		}
		if i == nchunks {
			if id != 0 {
				return nil, nil, invalid("the chunk table has no terminator")
			}
		} else if id == 0 {
			return nil, nil, invalid("a chunk has the terminator's id")
		}
		prevOff = off
	}
	l := &layer{fanout: chunks[chunkOIDF], oidl: chunks[chunkOIDL], cdat: chunks[chunkCDAT], edge: chunks[chunkEDGE]}
	if len(l.fanout) != 256*4 {
		return nil, nil, invalid("fanout of %d bytes", len(l.fanout))
	}
	last := uint32(0)
	for i := 0; i < 256; i++ {
		f := binary.BigEndian.Uint32(l.fanout[4*i:])
		if f < last {
			return nil, nil, invalid("the fanout decreases")
		}
		last = f
	}
	if last > maxCommits { // the format's bound, before the size is derived from it
		return nil, nil, invalid("a layer of %d commits is over the bound", last)
	}
	l.n = last
	if uint64(len(l.oidl)) != uint64(l.n)*hashLen || uint64(len(l.cdat)) != uint64(l.n)*cdatStride {
		return nil, nil, invalid("the id or data chunk does not hold %d commits", l.n)
	}
	for i := uint32(0); i < l.n; i++ {
		id := l.oidl[int(i)*hashLen : int(i+1)*hashLen]
		if i > 0 && bytes.Compare(l.oidl[int(i-1)*hashLen:int(i)*hashLen], id) >= 0 {
			return nil, nil, invalid("the ids are not strictly ascending")
		}
		b := int(id[0])
		lo := uint32(0)
		if b > 0 {
			lo = binary.BigEndian.Uint32(l.fanout[4*(b-1):])
		}
		if i < lo || i >= binary.BigEndian.Uint32(l.fanout[4*b:]) {
			return nil, nil, invalid("an id is outside the fanout of its first byte")
		}
	}
	if len(l.edge)%4 != 0 {
		return nil, nil, invalid("edge chunk of %d bytes", len(l.edge))
	}
	if len(l.edge) > 0 && l.edge[len(l.edge)-4]&0x80 == 0 {
		return nil, nil, invalid("the last edge does not end a list")
	}
	if nbase > 0 {
		list := chunks[chunkBASE]
		if len(list) != nbase*hashLen {
			return nil, nil, invalid("base list of %d bytes", len(list))
		}
		for i, b := range bases {
			if !bytes.Equal(list[i*hashLen:(i+1)*hashLen], b) {
				return nil, nil, invalid("base %d is not the chain's", i)
			}
		}
	}
	if nbase == 0 {
		// A graph on its own: every position is its own.
		if err := l.checkParents(l.n); err != nil {
			return nil, nil, err
		}
	}
	return l, sum, nil
}

// checkParents checks every parent position and edge of the layer against the
// positions it may name: those of the layers below it and its own, below limit.
func (l *layer) checkParents(total uint32) error {
	for i := 0; i < len(l.edge); i += 4 {
		if binary.BigEndian.Uint32(l.edge[i:])&^edgeMarker >= total {
			return invalid("an edge names a commit out of the graph")
		}
	}
	for i := uint32(0); i < l.n; i++ {
		d := l.cdat[int(i)*cdatStride+hashLen:]
		p1, p2 := binary.BigEndian.Uint32(d), binary.BigEndian.Uint32(d[4:])
		self := l.base + i
		if p1 != noParent && p1 >= total {
			return invalid("a parent is out of the graph")
		}
		if p1 == self {
			return invalid("a commit is its own parent")
		}
		switch {
		case p2 == noParent:
		case p2&edgeMarker != 0:
			if p1 == noParent {
				return invalid("a second parent without a first")
			}
			if uint64(p2&^edgeMarker)*4 >= uint64(len(l.edge)) {
				return invalid("an edge index is out of the edge chunk")
			}
			// Count the list: Lookup builds a slice of this length, so a list as
			// long as the chunk would turn a few bytes of CDAT into megabytes.
			n := 1 // the first parent
			for e := int(p2&^edgeMarker) * 4; ; e += 4 {
				v := binary.BigEndian.Uint32(l.edge[e:])
				if v&^edgeMarker == self {
					return invalid("a commit is its own parent")
				}
				n++
				if n > MaxParents {
					return invalid("a commit with more than %d parents", MaxParents)
				}
				if v&edgeMarker != 0 {
					break
				}
			}
		case p2 >= total:
			return invalid("a parent is out of the graph")
		default:
			if p1 == noParent {
				return invalid("a second parent without a first")
			}
			if p2 == self {
				return invalid("a commit is its own parent")
			}
		}
	}
	return nil
}

// find returns the layer and the index of id.
func (g *Graph) find(id packfile.ID) (*layer, uint32, bool) {
	for i := len(g.layers) - 1; i >= 0; i-- {
		l := g.layers[i]
		b := int(id[0])
		lo := uint32(0)
		if b > 0 {
			lo = binary.BigEndian.Uint32(l.fanout[4*(b-1):])
		}
		hi := binary.BigEndian.Uint32(l.fanout[4*b:])
		k := sort.Search(int(hi-lo), func(j int) bool {
			o := int(lo) + j
			return bytes.Compare(l.oidl[o*hashLen:(o+1)*hashLen], id[:]) >= 0
		})
		if o := lo + uint32(k); o < hi && bytes.Equal(l.oidl[int(o)*hashLen:int(o+1)*hashLen], id[:]) {
			return l, o, true
		}
	}
	return nil, 0, false
}

// idAt is the id of the commit at a global position.
func (g *Graph) idAt(pos uint32) (id packfile.ID) {
	// The layers are few: the last whose base is not above pos holds it.
	for i := len(g.layers) - 1; i >= 0; i-- {
		if l := g.layers[i]; l.base <= pos {
			copy(id[:], l.oidl[int(pos-l.base)*hashLen:])
			return id
		}
	}
	return id // unreachable: pos was checked below total, and layer 0 has base 0
}

// Lookup returns what the graph holds of a commit; ok is false when it does not
// hold it (the commit is read then).
func (g *Graph) Lookup(id packfile.ID) (c Commit, ok bool) {
	l, i, ok := g.find(id)
	if !ok {
		return Commit{}, false
	}
	d := l.cdat[int(i)*cdatStride:]
	copy(c.Tree[:], d)
	p1 := binary.BigEndian.Uint32(d[hashLen:])
	p2 := binary.BigEndian.Uint32(d[hashLen+4:])
	if p1 != noParent {
		c.Parents = append(c.Parents, g.idAt(p1))
	}
	switch {
	case p2 == noParent:
	case p2&edgeMarker == 0:
		c.Parents = append(c.Parents, g.idAt(p2))
	default:
		// Open checked every edge and that the last one ends a list, so the loop
		// ends inside the chunk.
		for e := int(p2&^edgeMarker) * 4; e+4 <= len(l.edge); e += 4 {
			v := binary.BigEndian.Uint32(l.edge[e:])
			c.Parents = append(c.Parents, g.idAt(v&^edgeMarker))
			if v&edgeMarker != 0 {
				break
			}
		}
	}
	w := d[hashLen+8:]
	c.When = int64(uint64(binary.BigEndian.Uint32(w)&3)<<32 | uint64(binary.BigEndian.Uint32(w[4:])))
	return c, true
}
