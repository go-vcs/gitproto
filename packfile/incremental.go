package packfile

// Git 2.98's incremental connectivity check (connected.c, builtin/rev-list.c
// --connectivity-check, tree-verify.c and revision.c's limit_list at
// v2.98.0, described in Documentation/technical/connectivity-check.adoc),
// ported: the history walk that stops at what the refs reach, and the
// verification of the new commits' trees against their parents' trees.

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
)

// ReachMode is git's transfer.connectivityCheck.
type ReachMode uint8

// The modes of CheckReachable.
const (
	// ReachFull marks the whole tree of every boundary commit as known and
	// walks every object of the new commits that is not marked.
	ReachFull ReachMode = iota
	// ReachIncremental compares each new commit's tree with its parents' trees
	// and descends only into what changed.
	ReachIncremental
	// ReachAuto is incremental up to MaxCommits new commits, full above.
	ReachAuto
)

func (m ReachMode) String() string {
	switch m {
	case ReachFull:
		return "full"
	case ReachIncremental:
		return "incremental"
	case ReachAuto:
		return "auto"
	}
	return "ReachMode(" + strconv.Itoa(int(m)) + ")"
}

// DefaultAutoCommits is the number of new commits up to which ReachAuto is
// incremental (git's INCREMENTAL_MAX_COMMITS).
const DefaultAutoCommits = 1000

const (
	// maxTreeDepth is git's default core.maxTreeDepth.
	maxTreeDepth = 2048
	// walkSlop is revision.c's SLOP.
	walkSlop = 5

	defaultReachWork = 4 << 30
	defaultReachLive = 512 << 20
)

// ReachOptions configure CheckReachable. The zero value is the full check with
// the default bounds.
type ReachOptions struct {
	Mode ReachMode
	// AutoCommits is ReachAuto's threshold. It is read only when
	// HasAutoCommits is set (0 is then a threshold of zero commits), else the
	// threshold is DefaultAutoCommits.
	AutoCommits    uint64
	HasAutoCommits bool
	// MaxWorkBytes bounds the bytes of store objects read and of tree entries
	// scanned by one check (default 4 GiB), MaxLiveBytes what it holds in
	// memory at once (default 512 MiB). They are NOT the push's budget: this
	// work is proportional to the history and the trees of the repository, not
	// to the bytes received.
	MaxWorkBytes int64
	MaxLiveBytes int64
}

// ParseReachMode reads a transfer.connectivityCheck value: "full",
// "incremental", "auto" or "auto=<n>", case-insensitive, <n> with git's
// optional k, m or g suffix. git-receive-pack warns and uses "full" for any
// other value; ok is then false and the options are the full check.
func ParseReachMode(s string) (o ReachOptions, ok bool) {
	switch l := strings.ToLower(s); l {
	case "full":
		return ReachOptions{}, true
	case "incremental":
		return ReachOptions{Mode: ReachIncremental}, true
	case "auto":
		return ReachOptions{Mode: ReachAuto}, true
	default:
		v, found := strings.CutPrefix(l, "auto=")
		if !found {
			return ReachOptions{}, false
		}
		n, ok := parseGitULong(v)
		if !ok {
			return ReachOptions{}, false
		}
		return ReachOptions{Mode: ReachAuto, AutoCommits: n, HasAutoCommits: true}, true
	}
}

// parseGitULong is git_parse_ulong on an already lower-cased string: strtoumax
// in base 0 with a unit factor, no sign but '+'.
func parseGitULong(s string) (uint64, bool) {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	s = strings.TrimPrefix(s, "+")
	factor := uint64(1)
	if n := len(s); n > 0 {
		switch s[n-1] {
		case 'k':
			factor, s = 1<<10, s[:n-1]
		case 'm':
			factor, s = 1<<20, s[:n-1]
		case 'g':
			factor, s = 1<<30, s[:n-1]
		}
	}
	// ParseUint's base 0 also takes "0b", "0o" and underscores; strtoumax does
	// not.
	if strings.HasPrefix(s, "0b") || strings.HasPrefix(s, "0o") || strings.Contains(s, "_") {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 0, 64)
	if err != nil || n > math.MaxUint64/factor {
		return 0, false
	}
	return n * factor, true
}

// ReachReport says what CheckReachable did.
type ReachReport struct {
	// Mode is ReachFull or ReachIncremental: what ran.
	Mode ReachMode
	// NewCommits is the number of commits of the tips that the refs do not
	// reach.
	NewCommits int
	// Trees is the number of trees whose entries were verified.
	Trees int
}

// CheckReachable is CheckConnectivity followed by git's own walk, from the tips
// down to what refs (the values of the repository's refs before the push,
// without those git's receive.hideRefs excludes) reach. It refuses everything
// CheckConnectivity refuses, and also the hole that check cannot see: a new
// object that names a store object which no ref reaches and whose closure is
// incomplete. With no refs the full check is made, as git does.
//
// The store's invariant is relaxed accordingly: only what refs reach is trusted
// to be complete.
//
// The verdict of ReachIncremental and of ReachFull is meant to be git's for the
// same mode. The known differences, which the tests hold, are three refusals of
// what git accepts and one acceptance of what it refuses:
//
//   - a tree entry with a blob mode that names a tree or a commit: git's full
//     check accepts it unless it read that object elsewhere in the walk, and so
//     does its incremental one under a pushed tag;
//   - a tree entry of a mode git does not know (0, 644, 10000, 170000) that
//     names an absent object: git takes it for a gitlink;
//   - a tag whose object line is in upper case;
//   - an object that what the refs name gives a type it does not have, or two
//     different types (a ref to a tag of a commit that says "type blob"): git
//     can refuse every push for it, here the push is judged. Such a tag vouches
//     for nothing; a commit of a ref whose parent is of another type still
//     vouches for itself and its tree.
//
// ErrNotConnected names a missing object, ErrCorrupt a type mismatch or a
// malformed object, ErrLimit a bound (including a tree nesting deeper than
// 2048). The push's deadline applies, as to CheckConnectivity.
func CheckReachable(ctx context.Context, res *Result, st Store, refs []ID, tips []Tip, o ReachOptions) (ReachReport, error) {
	var rep ReachReport
	ctx, release, err := res.begin(ctx)
	if err != nil {
		return rep, err
	}
	defer release()
	if err := res.linkCheck(ctx, st, tips); err != nil {
		return rep, err
	}
	if o.Mode > ReachAuto || o.MaxWorkBytes < 0 || o.MaxLiveBytes < 0 {
		return rep, errors.New("packfile: invalid ReachOptions")
	}
	if len(tips) == 0 {
		return rep, nil
	}
	r := &reach{
		ctx: ctx, res: res, st: st,
		b:       &budget{maxInfl: cmpOr(o.MaxWorkBytes, defaultReachWork), maxLive: cmpOr(o.MaxLiveBytes, defaultReachLive)},
		commits: map[ID]*commitNode{},
		trees:   map[ID]uint8{},
		blobs:   map[ID]struct{}{},
		types:   map[ID]Type{},
	}
	if h := res.ix.hooks; h != nil && h.budget != nil {
		h.budget(r.b)
	}
	if len(refs) == 0 {
		o.Mode = ReachFull // nothing to stop at
	}
	err = r.run(refs, tips, o, &rep)
	if err == nil {
		err = res.alive(ctx)
	}
	return rep, err
}

func cmpOr(v, def int64) int64 {
	if v == 0 {
		return def
	}
	return v
}

type commitNode struct {
	id      ID
	tree    ID
	parents []ID
	date    uint64
	seq     int // queue insertion order, which breaks date ties
	parsed  bool
	// The flags of revision.c.
	uninteresting, seen, inQueue bool
}

const (
	treeTrusted  uint8 = 1 // assumed or verified complete; its entries not listed
	treeExpanded uint8 = 2 // its entries are published as trusted
)

type reach struct {
	ctx context.Context
	res *Result
	st  Store
	b   *budget
	// packed holds the content of the pack's commits, trees and tags, inflated
	// by one replay the first time one of them is needed.
	packed  map[ID][]byte
	commits map[ID]*commitNode
	trees   map[ID]uint8
	blobs   map[ID]struct{}
	types   map[ID]Type // the store's answers
	ticks   int
	report  *ReachReport
}

// tick looks at the deadline every 1024 steps.
func (r *reach) tick() error {
	if r.ticks++; r.ticks&1023 != 1 {
		return nil
	}
	return r.res.alive(r.ctx)
}

func (r *reach) typeOf(id ID) (Type, error) {
	if t, ok := r.res.Types[id]; ok {
		return t, nil
	}
	if t, ok := r.types[id]; ok {
		return t, nil
	}
	if err := r.tick(); err != nil {
		return 0, err
	}
	if r.st == nil {
		return 0, notConnected("object", id)
	}
	t, ok, err := r.st.Type(r.ctx, id)
	if cerr := ctxError(r.ctx); cerr != nil {
		return 0, cerr
	}
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, notConnected("object", id)
	}
	if t < Commit || t > Tag {
		return 0, corrupt("the store answers %s for %s", t, id)
	}
	if err := r.b.chargeLive(seenEntryBytes); err != nil {
		return 0, err
	}
	r.types[id] = t
	return t, nil
}

func notConnected(what string, id ID) error {
	return errNotConnected{what, id}
}

// errNotConnected formats only when it is printed: mark_tree_uninteresting
// drops the misses it meets.
type errNotConnected struct {
	what string
	id   ID
}

func (e errNotConnected) Error() string {
	return ErrNotConnected.Error() + ": " + e.what + " " + e.id.String()
}

func (e errNotConnected) Unwrap() error { return ErrNotConnected }

// content returns an object's content and type, from the pack or from the
// store. A content read from the store is charged to the work bound, and held
// (live) until done is called.
func (r *reach) content(id ID, want Type) (data []byte, done func(), err error) {
	if t, ok := r.res.Types[id]; ok {
		if t != want {
			return nil, nil, corrupt("object %s is a %s, a %s is required", id, t, want)
		}
		if err := r.capture(); err != nil {
			return nil, nil, err
		}
		return r.packed[id], func() {}, nil
	}
	if err := r.tick(); err != nil {
		return nil, nil, err
	}
	if r.st == nil {
		return nil, nil, notConnected(want.String(), id)
	}
	t, data, err := r.st.Read(r.ctx, id, r.res.ix.lim.MaxObjectBytes)
	if cerr := ctxError(r.ctx); cerr != nil {
		return nil, nil, cerr
	}
	if errors.Is(err, ErrNotFound) {
		return nil, nil, notConnected(want.String(), id)
	}
	if err != nil {
		return nil, nil, err
	}
	if t != want {
		return nil, nil, corrupt("object %s is a %s, a %s is required", id, t, want)
	}
	n := int64(len(data))
	if err := r.b.chargeWork(chStore, n); err != nil {
		return nil, nil, err
	}
	if err := r.b.chargeLive(n); err != nil {
		return nil, nil, err
	}
	return data, func() { r.b.releaseLive(n) }, nil
}

// capture replays the pack once and keeps every object that is not a blob.
func (r *reach) capture() error {
	if r.packed != nil {
		return nil
	}
	r.packed = map[ID][]byte{}
	return r.res.replayLocked(r.ctx, func(id ID, t Type, data []byte) error {
		if t == Blob {
			return nil
		}
		if _, ok := r.packed[id]; ok {
			return nil
		}
		if err := r.b.chargeLive(int64(len(data)) + seenEntryBytes); err != nil {
			return err
		}
		r.packed[id] = bytes.Clone(data)
		return nil
	})
}

// node is the commit's flags, made on first use; the commit need not exist.
func (r *reach) node(id ID) (*commitNode, error) {
	if c := r.commits[id]; c != nil {
		return c, nil
	}
	if err := r.b.chargeLive(commitNodeBytes); err != nil {
		return nil, err
	}
	c := &commitNode{id: id}
	r.commits[id] = c
	return c, nil
}

const commitNodeBytes = 192 // the node, its map entry and queue slots

// parse reads the commit's tree, parents and committer date.
func (r *reach) parse(c *commitNode) error {
	if c.parsed {
		return nil
	}
	data, done, err := r.content(c.id, Commit)
	if err != nil {
		return err
	}
	defer done()
	line, rest, ok := nextLine(data)
	v, has := bytes.CutPrefix(line, []byte("tree "))
	id, isID := hexID(v)
	if !ok || !has || !isID {
		return corrupt("commit %s: no tree line", c.id)
	}
	c.tree = id
	for {
		line, rest, ok = nextLine(rest)
		v, has = bytes.CutPrefix(line, []byte("parent "))
		if !ok || !has {
			break
		}
		id, isID := hexID(v)
		if !isID {
			return corrupt("commit %s: malformed parent", c.id)
		}
		if err := r.b.chargeLive(idBytes); err != nil {
			return err
		}
		c.parents = append(c.parents, id)
	}
	// parse_commit_date: a date it cannot read is 0.
	for ok {
		if v, has = bytes.CutPrefix(line, []byte("committer ")); has {
			c.date = commitDate(v)
			break
		}
		if len(line) == 0 {
			break
		}
		line, rest, ok = nextLine(rest)
	}
	c.parsed = true
	return nil
}

func commitDate(ident []byte) uint64 {
	i := bytes.LastIndexByte(ident, '>')
	if i < 0 {
		return 0
	}
	f := bytes.TrimLeft(ident[i+1:], " ")
	end := 0
	for end < len(f) && f[end] >= '0' && f[end] <= '9' {
		end++
	}
	n, err := strconv.ParseUint(string(f[:end]), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// peel follows tags to the object they end on. With an error, the id is that of
// the object that could not be read, or is not what the tag before it says.
func (r *reach) peel(id ID) (ID, Type, error) {
	declared := Type(0) // by the tag before, if there is one
	for {
		t, err := r.typeOf(id)
		if err == nil && declared != 0 && t != declared {
			return id, t, corrupt("tagged object %s is a %s, not a %s", id, t, declared)
		}
		if err != nil || t != Tag {
			return id, t, err
		}
		data, done, err := r.content(id, Tag)
		if err != nil {
			return id, t, err
		}
		line, rest, ok := nextLine(data)
		v, has := bytes.CutPrefix(line, []byte("object "))
		next, isID := hexID(v)
		names, typed := tagType(rest)
		short := len(data) < minTagBytes
		done()
		if !ok || !has || !isID {
			return id, t, corrupt("tag %s: no object line", id)
		}
		if !typed || short {
			return id, t, corrupt("tag %s: malformed", id)
		}
		// Charged so that a store that answers a loop of tags ends.
		if err := r.b.chargeWork(chScan, int64(len(line))); err != nil {
			return id, t, err
		}
		id, declared = next, names
	}
}

const minTagBytes = 64 // git reads no smaller tag

// tagType reads what follows a tag's object line as git's parse_tag_buffer
// does, for the type the tag declares. It is laxer than parseTag, as git is
// with the tags a repository already holds: the tag's name and its tagger may
// be anything.
func tagType(rest []byte) (declared Type, ok bool) {
	line, rest, _ := nextLine(rest)
	v, has := bytes.CutPrefix(line, []byte("type "))
	if !has || len(v) >= 20 {
		return 0, false
	}
	name, _, _ := bytes.Cut(v, []byte{0}) // git compares C strings
	for _, t := range []Type{Commit, Tree, Blob, Tag} {
		if string(name) == t.String() {
			declared = t
		}
	}
	line, _, _ = nextLine(rest)
	return declared, declared != 0 && bytes.HasPrefix(line, []byte("tag "))
}

// commitQueue is git's prio_queue by commit date: newest first, and first in,
// first out among equal dates.
type commitQueue []*commitNode

func (q commitQueue) Len() int { return len(q) }
func (q commitQueue) Less(i, j int) bool {
	if q[i].date != q[j].date {
		return q[i].date > q[j].date
	}
	return q[i].seq < q[j].seq
}
func (q commitQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *commitQueue) Push(x any)   { *q = append(*q, x.(*commitNode)) }
func (q *commitQueue) Pop() any {
	o := *q
	c := o[len(o)-1]
	*q = o[:len(o)-1]
	return c
}

type walk struct {
	*reach
	q   commitQueue
	seq int
	// cache is everybody_uninteresting's interesting_cache.
	cache *commitNode
}

func (w *walk) put(c *commitNode) {
	c.seen, c.inQueue = true, true
	w.seq++
	c.seq = w.seq
	heap.Push(&w.q, c)
}

// markParents is mark_parents_uninteresting.
func (w *walk) markParents(c *commitNode) error {
	stack := []*commitNode{c}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, id := range c.parents {
			if err := w.tick(); err != nil {
				return err
			}
			p, err := w.node(id)
			if err != nil {
				return err
			}
			if p.uninteresting {
				continue
			}
			p.uninteresting = true
			if p.parsed {
				stack = append(stack, p)
			}
		}
	}
	return nil
}

func (w *walk) processParents(c *commitNode) error {
	for _, id := range c.parents {
		p, err := w.node(id)
		if err != nil {
			return err
		}
		if c.uninteresting {
			p.uninteresting = true
		}
		if err := w.parse(p); err != nil {
			// The history behind the boundary is not checked.
			if c.uninteresting && isVerdict(err) {
				continue
			}
			return err
		}
		if c.uninteresting {
			if err := w.markParents(p); err != nil {
				return err
			}
		}
		if !p.seen {
			w.put(p)
		}
	}
	return nil
}

// stillInteresting is revision.c's still_interesting.
func (w *walk) stillInteresting(date uint64, slop int) (int, error) {
	if len(w.q) == 0 {
		return 0, nil
	}
	if date <= w.q[0].date {
		return walkSlop, nil
	}
	if c := w.cache; c != nil && c.inQueue && !c.uninteresting {
		return walkSlop, nil
	}
	for _, c := range w.q {
		if err := w.tick(); err != nil {
			return 0, err
		}
		if !c.uninteresting {
			w.cache = c
			return walkSlop, nil
		}
	}
	return slop - 1, nil
}

// limit is limit_list: the commits the tips reach and the refs do not, in the
// order they were met.
func (w *walk) limit() ([]*commitNode, error) {
	slop, date := walkSlop, uint64(math.MaxUint64)
	var list []*commitNode
	for len(w.q) > 0 {
		c := heap.Pop(&w.q).(*commitNode)
		c.inQueue = false
		if err := w.tick(); err != nil {
			return nil, err
		}
		if err := w.processParents(c); err != nil {
			return nil, err
		}
		if c.uninteresting {
			if err := w.markParents(c); err != nil {
				return nil, err
			}
			var err error
			if slop, err = w.stillInteresting(date, slop); err != nil {
				return nil, err
			}
			if slop > 0 {
				continue
			}
			break
		}
		date = c.date
		list = append(list, c)
	}
	return list, nil
}

type pendingObject struct {
	id ID
	t  Type
}

// isVerdict tells an object that is missing or malformed from a failure to know
// (the store's, a bound, the deadline).
func isVerdict(err error) bool {
	return errors.Is(err, ErrNotConnected) || errors.Is(err, ErrCorrupt)
}

// excuse returns the error of reading a ref, about the object id, unless git
// passes it over: the object a ref names has to be readable; what the tag it
// names leads to does not, and then the ref vouches for nothing. Such a ref is
// put in broken. The parents of a ref's commit are not read here: one that is
// unreadable is passed over by processParents, and the commit still vouches.
func (r *reach) excuse(broken map[ID]bool, ref, id ID, err error) error {
	if id == ref || !isVerdict(err) {
		return err
	}
	if err := r.b.chargeLive(seenEntryBytes); err != nil {
		return err
	}
	broken[ref] = true
	return nil
}

func (r *reach) run(refs []ID, tips []Tip, o ReachOptions, rep *ReachReport) error {
	r.report = rep
	w := &walk{reach: r}
	var others, known []pendingObject
	broken := map[ID]bool{}
	// The refs first: what they name is uninteresting even when a tip names it
	// too.
	for _, ref := range refs {
		id, t, err := r.peel(ref)
		err = r.excuse(broken, ref, id, err)
		if err != nil {
			return err
		}
		if broken[ref] {
			continue
		}
		if t != Commit {
			known = append(known, pendingObject{id, t})
			continue
		}
		c, err := r.node(id)
		if err != nil {
			return err
		}
		if err := r.excuse(broken, ref, id, r.parse(c)); err != nil {
			return err
		}
		if broken[ref] {
			continue
		}
		c.uninteresting = true
		if err := w.markParents(c); err != nil {
			return err
		}
		if !c.seen {
			w.put(c)
		}
	}
	for _, tip := range tips {
		if broken[tip.ID] {
			continue // a ref already names it: nothing new
		}
		id, t, err := r.peel(tip.ID)
		if err != nil {
			return err
		}
		if t != Commit {
			others = append(others, pendingObject{id, t})
			continue
		}
		c, err := r.node(id)
		if err != nil {
			return err
		}
		if err := r.parse(c); err != nil {
			return err
		}
		if !c.seen {
			w.put(c)
		}
	}
	// Every queued commit uninteresting: there is nothing new, and limit_list
	// would only walk the slop.
	list := []*commitNode(nil)
	for _, c := range w.q {
		if !c.uninteresting {
			var err error
			if list, err = w.limit(); err != nil {
				return err
			}
			break
		}
	}
	var news []*commitNode
	for _, c := range list {
		if !c.uninteresting {
			news = append(news, c)
		}
	}
	rep.NewCommits = len(news)

	limit := uint64(DefaultAutoCommits)
	if o.HasAutoCommits {
		limit = o.AutoCommits
	}
	mode := o.Mode
	if mode == ReachAuto {
		mode = ReachFull
		if uint64(len(news)) <= limit {
			mode = ReachIncremental
		}
	}
	rep.Mode = mode

	for _, k := range known {
		switch k.t {
		case Tree:
			if err := r.markTree(k.id, 0); err != nil {
				return err
			}
		case Blob:
			if err := r.trustBlob(k.id); err != nil {
				return err
			}
		}
	}
	if mode == ReachIncremental {
		if err := r.verifyCommits(news); err != nil {
			return err
		}
	} else if err := r.verifyFull(list); err != nil {
		return err
	}
	for _, p := range others {
		var err error
		if p.t == Tree {
			err = r.verifyTree(p.id, nil, 0)
		} else {
			err = r.verifyBlob(p.id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// verifyFull is mark_edges_uninteresting followed by the object walk of the new
// commits.
func (r *reach) verifyFull(list []*commitNode) error {
	for _, c := range list {
		if c.uninteresting {
			if err := r.markTree(c.tree, 0); err != nil {
				return err
			}
			continue
		}
		for _, id := range c.parents {
			p := r.commits[id]
			if p == nil || !p.uninteresting || !p.parsed {
				continue
			}
			if err := r.markTree(p.tree, 0); err != nil {
				return err
			}
		}
	}
	for _, c := range list {
		if !c.uninteresting {
			if err := r.verifyTree(c.tree, nil, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyCommits verifies the new commits parents first, each against its
// parents' trees.
func (r *reach) verifyCommits(news []*commitNode) error {
	isNew := make(map[ID]*commitNode, len(news))
	if err := r.b.chargeLive(int64(len(news)) * (seenEntryBytes + visitedEntryBytes)); err != nil {
		return err
	}
	for _, c := range news {
		isNew[c.id] = c
	}
	done := make(map[ID]bool, len(news))
	type frame struct {
		c    *commitNode
		next int
	}
	for i := len(news) - 1; i >= 0; i-- {
		if _, ok := done[news[i].id]; ok {
			continue
		}
		done[news[i].id] = false
		stack := []frame{{c: news[i]}}
		for len(stack) > 0 {
			if err := r.tick(); err != nil {
				return err
			}
			f := &stack[len(stack)-1]
			if f.next < len(f.c.parents) {
				p := isNew[f.c.parents[f.next]]
				f.next++
				if p == nil {
					continue
				}
				if finished, visited := done[p.id]; !visited {
					done[p.id] = false
					stack = append(stack, frame{c: p})
				} else if !finished {
					return corrupt("commit %s is its own ancestor", p.id)
				}
				continue
			}
			if err := r.verifyCommit(f.c); err != nil {
				return err
			}
			done[f.c.id] = true
			stack = stack[:len(stack)-1]
		}
	}
	return nil
}

// verifyCommit is verify_commit_tree.
func (r *reach) verifyCommit(c *commitNode) error {
	bases := make([]ID, 0, len(c.parents))
	for _, id := range c.parents {
		p, err := r.node(id)
		if err != nil {
			return err
		}
		if err := r.parse(p); err != nil {
			return err
		}
		if err := r.trustTree(p.tree); err != nil {
			return err
		}
		bases = append(bases, p.tree)
	}
	return r.verifyTree(c.tree, bases, 0)
}

func (r *reach) trustTree(id ID) error {
	if _, ok := r.trees[id]; ok {
		return nil
	}
	if err := r.b.chargeLive(seenEntryBytes); err != nil {
		return err
	}
	r.trees[id] = treeTrusted
	return nil
}

func (r *reach) trustBlob(id ID) error {
	if _, ok := r.blobs[id]; ok {
		return nil
	}
	if err := r.b.chargeLive(seenEntryBytes); err != nil {
		return err
	}
	r.blobs[id] = struct{}{}
	return nil
}

// verifyBlob checks that a blob nothing vouches for exists and is one.
func (r *reach) verifyBlob(id ID) error {
	if _, ok := r.blobs[id]; ok {
		return nil
	}
	t, err := r.typeOf(id)
	if err != nil {
		return err
	}
	if t != Blob {
		return corrupt("object %s is a %s, a blob is required", id, t)
	}
	return r.trustBlob(id)
}

type treeEntry struct {
	name  []byte
	id    ID
	isDir bool
}

// nextEntry reads the next entry of a tree that is not a gitlink; ok is false
// at the end.
func nextEntry(b []byte) (e treeEntry, rest []byte, ok bool, err error) {
	for len(b) > 0 {
		var mode uint32
		i := 0
		for ; i < len(b) && b[i] != ' '; i++ {
			if b[i] < '0' || b[i] > '7' || mode > 1<<20 {
				return e, nil, false, corrupt("tree: bad mode")
			}
			mode = mode<<3 | uint32(b[i]-'0')
		}
		if i == 0 || i == len(b) {
			return e, nil, false, corrupt("tree: entry without a mode")
		}
		b = b[i+1:]
		nul := bytes.IndexByte(b, 0)
		if nul <= 0 || len(b)-nul-1 < len(ID{}) {
			return e, nil, false, corrupt("tree: truncated entry")
		}
		e.name = b[:nul]
		copy(e.id[:], b[nul+1:])
		b = b[nul+1+len(ID{}):]
		switch mode & 0o170000 {
		case 0o160000: // a commit of another repository
			continue
		case 0o040000:
			e.isDir = true
		}
		return e, b, true, nil
	}
	return e, nil, false, nil
}

// compareEntries is base_name_compare: a directory sorts as name + "/".
func compareEntries(a, b treeEntry) int {
	n := min(len(a.name), len(b.name))
	if c := bytes.Compare(a.name[:n], b.name[:n]); c != 0 {
		return c
	}
	next := func(e treeEntry) int {
		if len(e.name) > n {
			return int(e.name[n])
		}
		if e.isDir {
			return '/'
		}
		return 0
	}
	return next(a) - next(b)
}

type treeItem struct {
	treeEntry
	bases []ID // the trees of the same name in the base trees
}

const treeItemBytes = 72

// verifyTree is tree-verify.c's verify_tree: with no base trees it is the plain
// walk of what nothing vouches for.
func (r *reach) verifyTree(id ID, bases []ID, depth int) error {
	if depth > maxTreeDepth {
		return limitErr("trees nested more than %d deep", maxTreeDepth)
	}
	if r.trees[id] >= treeTrusted {
		return nil
	}
	data, done, err := r.content(id, Tree)
	if err != nil {
		return err
	}
	defer done()
	if err := r.b.chargeWork(chScan, int64(len(data))); err != nil {
		return err
	}
	var charged int64
	defer func() { r.b.releaseLive(charged) }()
	charge := func(n int64) error {
		if err := r.b.chargeLive(n); err != nil {
			return err
		}
		charged += n
		return nil
	}
	var items []treeItem
	subtrees := false
	for rest := data; ; {
		e, more, ok, err := nextEntry(rest)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		rest = more
		if err := r.tick(); err != nil {
			return err
		}
		if e.isDir {
			if r.trees[e.id] >= treeTrusted {
				continue
			}
			subtrees = true
		} else if _, ok := r.blobs[e.id]; ok {
			continue
		}
		if err := charge(treeItemBytes); err != nil {
			return err
		}
		items = append(items, treeItem{treeEntry: e})
	}
	for i := 0; len(items) > 0 && i < len(bases); i++ {
		if err := r.scanBase(bases[i], items, subtrees, charge); err != nil {
			return err
		}
	}
	for _, it := range items {
		if it.isDir {
			err = r.verifyTree(it.id, it.bases, depth+1)
		} else {
			err = r.verifyBlob(it.id)
		}
		if err != nil {
			return err
		}
	}
	if err := r.b.chargeLive(seenEntryBytes); err != nil {
		return err
	}
	r.trees[id] = treeExpanded
	r.report.Trees++
	return nil
}

// scanBase is scan_base_tree: it publishes the base's entries as trusted and
// pairs its directories with those of items.
func (r *reach) scanBase(id ID, items []treeItem, subtrees bool, charge func(int64) error) error {
	expanded := r.trees[id] == treeExpanded
	if expanded && !subtrees {
		return nil
	}
	data, done, err := r.content(id, Tree)
	if err != nil {
		return err
	}
	defer done()
	if err := r.b.chargeWork(chScan, int64(len(data))); err != nil {
		return err
	}
	wi := 0
	for rest := data; ; {
		e, more, ok, err := nextEntry(rest)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		rest = more
		if err := r.tick(); err != nil {
			return err
		}
		if subtrees {
			c := -1
			for ; wi < len(items); wi++ {
				if c = compareEntries(items[wi].treeEntry, e); c >= 0 {
					break
				}
			}
			if c == 0 && wi < len(items) && e.isDir && items[wi].isDir {
				if err := charge(2 * idBytes); err != nil {
					return err
				}
				items[wi].bases = append(items[wi].bases, e.id)
			}
		}
		if expanded {
			continue
		}
		if e.isDir {
			err = r.trustTree(e.id)
		} else {
			err = r.trustBlob(e.id)
		}
		if err != nil {
			return err
		}
	}
	if err := r.trustTree(id); err != nil {
		return err
	}
	r.trees[id] = treeExpanded
	return nil
}

// markTree is mark_tree_uninteresting: the whole tree is trusted, and what is
// missing under it, or is not the tree it is named as, is passed over.
func (r *reach) markTree(id ID, depth int) error {
	if depth > maxTreeDepth {
		return limitErr("trees nested more than %d deep", maxTreeDepth)
	}
	if _, ok := r.trees[id]; ok {
		return nil
	}
	if err := r.trustTree(id); err != nil {
		return err
	}
	data, done, err := r.content(id, Tree)
	if errors.Is(err, ErrNotConnected) {
		return nil
	}
	if errors.Is(err, ErrCorrupt) {
		return nil
	}
	if err != nil {
		return err
	}
	defer done()
	if err := r.b.chargeWork(chScan, int64(len(data))); err != nil {
		return err
	}
	for rest := data; ; {
		e, more, ok, err := nextEntry(rest)
		if err != nil || !ok {
			return err
		}
		rest = more
		if err := r.tick(); err != nil {
			return err
		}
		if e.isDir {
			err = r.markTree(e.id, depth+1)
		} else {
			err = r.trustBlob(e.id)
		}
		if err != nil {
			return err
		}
	}
}
