package packwrite

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/go-vcs/gitproto/packfile"
)

const (
	maxTagHops = 64
	// slop is how many commits are still looked at once only commits the
	// client has are left in the queue, to absorb clock skew (git's value).
	slop = 5
)

// tagTarget reads a tag and returns what it points at and the type it declares.
func (b *builder) tagTarget(tag packfile.ID) (packfile.ID, packfile.Type, error) {
	t, data, err := b.read(tag)
	if err != nil {
		return packfile.ID{}, 0, refuse("tag "+tag.String(), err)
	}
	if t != packfile.Tag {
		return packfile.ID{}, 0, refuse("object "+tag.String()+" is not a tag", packfile.ErrCorrupt)
	}
	links, err := packfile.ParseObject(packfile.Tag, data)
	if err != nil || len(links) != 1 {
		return packfile.ID{}, 0, refuse("tag "+tag.String(), orErr(err, packfile.ErrCorrupt))
	}
	return links[0].To, links[0].Want, nil
}

// wants sorts the wanted objects by what they are, following tags to what
// they point at (the tags themselves go in the pack).
func (b *builder) wants(ids []packfile.ID) (commits, trees, blobs, tags []packfile.ID, err error) {
	for _, id := range ids {
		cur := id
		for hops := 0; ; hops++ {
			if hops > maxTagHops {
				return nil, nil, nil, nil, limitErr("tag chain too long")
			}
			t, found, err := b.src.Type(b.ctx, cur)
			if err != nil || !found {
				return nil, nil, nil, nil, refuse("wanted object "+cur.String(), orErr(err, packfile.ErrNotFound))
			}
			switch t {
			case packfile.Commit:
				commits = append(commits, cur)
			case packfile.Tree:
				trees = append(trees, cur)
			case packfile.Blob:
				blobs = append(blobs, cur)
			case packfile.Tag:
				tags = append(tags, cur)
				next, _, err := b.tagTarget(cur)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				cur = next
				continue
			default:
				return nil, nil, nil, nil, refuse("wanted object "+cur.String(), packfile.ErrCorrupt)
			}
			break
		}
	}
	return commits, trees, blobs, tags, nil
}

// haves marks what the client has that is not a commit (a tag is followed to
// what it points at) and returns its commits. A have this repository does not
// know is ignored, as git does.
func (b *builder) haves(ids []packfile.ID) ([]packfile.ID, error) {
	var commits []packfile.ID
	for _, id := range ids {
		cur := id
		for hops := 0; hops <= maxTagHops; hops++ {
			t, found, err := b.src.Type(b.ctx, cur)
			if err != nil {
				if ctxErr(err) {
					return nil, err
				}
				break
			}
			if !found {
				break
			}
			if t == packfile.Tag {
				if _, err := b.markUnint(cur); err != nil {
					return nil, err
				}
				next, _, err := b.tagTarget(cur)
				if err != nil {
					if ctxErr(err) {
						return nil, err
					}
					break
				}
				cur = next
				continue
			}
			switch t {
			case packfile.Commit:
				commits = append(commits, cur)
			case packfile.Tree:
				if err := b.markTree(cur); err != nil {
					return nil, err
				}
			case packfile.Blob:
				if _, err := b.markUnint(cur); err != nil {
					return nil, err
				}
			}
			break
		}
	}
	return commits, nil
}

// cnode is a commit met by the walk.
type cnode struct {
	id        packfile.ID
	tree      packfile.ID
	parents   []packfile.ID
	when      int64
	seq       int
	fromGraph bool // CommitInfo answered, the commit was not read
	unint     bool // the client has it
	inQ       bool
	done      bool
}

type cheap []*cnode

func (h cheap) Len() int { return len(h) }
func (h cheap) Less(i, j int) bool {
	if h[i].when != h[j].when {
		return h[i].when > h[j].when
	}
	return h[i].seq < h[j].seq
}
func (h cheap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *cheap) Push(x any)   { *h = append(*h, x.(*cnode)) }
func (h *cheap) Pop() any {
	old := *h
	n := old[len(old)-1]
	*h = old[:len(old)-1]
	return n
}

// commitTime is the committer's timestamp of a commit ParseObject accepted.
func commitTime(data []byte) int64 {
	i := bytes.Index(data, []byte("\ncommitter "))
	if i < 0 {
		return 0
	}
	line := data[i+1:]
	if j := bytes.IndexByte(line, '\n'); j >= 0 {
		line = line[:j]
	}
	// With no '>', k is -1 and the word read is "committer"; with nothing
	// after it, the word is empty. Neither parses: the commit sorts as time
	// 0, as with any other bad time.
	k := bytes.LastIndexByte(line, '>')
	word, _, _ := bytes.Cut(bytes.TrimLeft(line[k+1:], " "), []byte(" "))
	n, err := strconv.ParseInt(string(word), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// errGraphForged is what the check of a CommitInfo answer against the commit
// itself returns when they differ: walkCommits then walks again without it.
var errGraphForged = errors.New("packwrite: the commit-graph disagrees with the commit")

// readCommit reads and parses a commit object.
func (b *builder) readCommit(id packfile.ID) (*cnode, error) {
	t, data, err := b.read(id)
	if err != nil {
		return nil, err
	}
	if t != packfile.Commit {
		return nil, fmt.Errorf("object %s is a %s, not a commit: %w", id, t, packfile.ErrCorrupt)
	}
	links, err := packfile.ParseObject(packfile.Commit, data)
	if err != nil || len(links) == 0 {
		return nil, orErr(err, packfile.ErrCorrupt)
	}
	n := &cnode{id: id, tree: links[0].To, when: commitTime(data)}
	for _, l := range links[1:] {
		n.parents = append(n.parents, l.To)
	}
	return n, nil
}

// verify checks a node that came from CommitInfo against the commit it names:
// the tree and the parents (the time only orders the walk). A graph is as
// trustworthy as git takes it, but the commits the walk starts from and the
// boundary of what the client has decide what is left out of the pack, so those
// few are read.
func (b *builder) verify(n *cnode) error {
	if !n.fromGraph {
		return nil
	}
	real, err := b.readCommit(n.id)
	if err != nil {
		return err
	}
	if real.tree != n.tree || !slices.Equal(real.parents, n.parents) {
		return errGraphForged
	}
	n.fromGraph = false
	return nil
}

// walkCommits is git's rev-list: it returns the commits reachable from the
// wanted ones and not from the ones the client has, newest first, and marks
// the trees of the boundary as the client's. When CommitInfo disagrees with a
// commit the walk starts from or ends at, the walk is done again without it.
func (b *builder) walkCommits(wants, haves []packfile.ID) ([]*cnode, error) {
	start := b.bytes
	out, err := b.walkCommitsOnce(wants, haves)
	if errors.Is(err, errGraphForged) {
		b.commitInfo, b.bytes = nil, start
		return b.walkCommitsOnce(wants, haves)
	}
	return out, err
}

func (b *builder) walkCommitsOnce(wants, haves []packfile.ID) ([]*cnode, error) {
	nodes := map[packfile.ID]*cnode{}
	var q cheap
	qInt, seq := 0, 0
	fetch := func(id packfile.ID, root bool) (*cnode, error) {
		if n := nodes[id]; n != nil {
			return n, nil
		}
		if err := b.check(); err != nil {
			return nil, err
		}
		var n *cnode
		if b.commitInfo != nil {
			if tree, parents, when, ok := b.commitInfo(id); ok {
				n = &cnode{id: id, tree: tree, when: when, parents: parents, fromGraph: true}
			}
		}
		if n != nil && root {
			if err := b.verify(n); err != nil {
				return nil, err
			}
		}
		if n == nil {
			var err error
			if n, err = b.readCommit(id); err != nil {
				return nil, err
			}
		}
		if err := b.charge(int64(160 + 20*len(n.parents))); err != nil {
			return nil, err
		}
		nodes[id] = n
		return n, nil
	}
	get := func(id packfile.ID) (*cnode, error) { return fetch(id, false) }
	push := func(n *cnode) {
		if n.inQ || n.done {
			return
		}
		n.inQ = true
		seq++
		n.seq = seq
		heap.Push(&q, n)
		if !n.unint {
			qInt++
		}
	}
	mark := func(n *cnode) {
		stack := []*cnode{n}
		for len(stack) > 0 {
			x := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if x.unint {
				continue
			}
			x.unint = true
			if x.inQ {
				qInt--
			}
			for _, p := range x.parents {
				if pn := nodes[p]; pn != nil {
					stack = append(stack, pn)
				}
			}
		}
	}
	// As git does (mark_edges_uninteresting), only the trees of the
	// uninteresting parents of the commits sent are taken as held; the
	// client's other commits, which the walk happens to pop, are not.
	for _, h := range haves {
		n, err := fetch(h, true)
		if err != nil {
			if errors.Is(err, errGraphForged) || hard(err) {
				return nil, err
			}
			continue // a have that is not a commit we can read
		}
		mark(n)
		push(n)
	}
	for _, w := range wants {
		n, err := fetch(w, true)
		if err != nil {
			// refuse wraps err, so walkCommits still sees errGraphForged.
			return nil, refuse("commit "+w.String(), err)
		}
		push(n)
	}
	var popped []*cnode
	left := slop
	for len(q) > 0 {
		if qInt == 0 {
			if left--; left < 0 {
				break
			}
		} else {
			left = slop
		}
		n := heap.Pop(&q).(*cnode)
		n.inQ, n.done = false, true
		popped = append(popped, n)
		if !n.unint {
			qInt--
		}
		for _, p := range n.parents {
			pn, err := get(p)
			if err != nil {
				if n.unint && !hard(err) {
					continue // the client's history may be cut short
				}
				return nil, refuse("parent "+p.String()+" of commit "+n.id.String(), err)
			}
			if n.unint {
				mark(pn)
			}
			push(pn)
		}
	}
	var out []*cnode
	for _, n := range popped {
		if !n.unint {
			out = append(out, n)
		}
	}
	// The boundary decides which trees the client is taken to hold: read
	// those commits before trusting them.
	for _, n := range popped {
		if n.unint {
			continue
		}
		for _, p := range n.parents {
			if pn := nodes[p]; pn != nil && pn.unint {
				if err := b.verify(pn); err != nil {
					return nil, err
				}
			}
		}
	}
	// The client's commits: their ids are the bases a thin pack may use, and
	// the trees of the boundary are what it has.
	for _, n := range nodes {
		if !n.unint {
			continue
		}
		if _, err := b.markUnint(n.id); err != nil {
			return nil, err
		}
	}
	for _, n := range popped {
		if n.unint {
			continue
		}
		for _, p := range n.parents {
			if pn := nodes[p]; pn != nil && pn.unint {
				if err := b.markTree(pn.tree); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// walkTree adds a tree and everything under it that the client does not have.
func (b *builder) walkTree(root packfile.ID) error {
	stack := []packfile.ID{}
	_, added, err := b.add(root, packfile.Tree)
	if err != nil {
		return err
	}
	if added {
		stack = append(stack, root)
	}
	for len(stack) > 0 {
		if err := b.check(); err != nil {
			return err
		}
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		t, data, err := b.read(id)
		if err != nil {
			return refuse("tree "+id.String(), err)
		}
		if t != packfile.Tree {
			return refuse("object "+id.String()+" is not a tree", packfile.ErrCorrupt)
		}
		// The links are taken as the parse finds them, none stored. A tree
		// refused part way has added the objects before the fault, which does
		// not matter: the plan is refused as a whole.
		var stop error
		err = packfile.EachTreeLink(data, math.MaxInt, func(l packfile.Link) error {
			if err := b.check(); err != nil {
				stop = err
				return err
			}
			_, added, err := b.add(l.To, l.Want)
			if err != nil {
				stop = err
				return err
			}
			if added && l.Want == packfile.Tree {
				stack = append(stack, l.To)
			}
			return nil
		})
		if stop != nil {
			return stop
		}
		if err != nil {
			return refuse("tree "+id.String(), err)
		}
	}
	return nil
}
