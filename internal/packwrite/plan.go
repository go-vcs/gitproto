package packwrite

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// How an object is written.
const (
	modeFull  = iota // stored whole, copied
	modeDelta        // stored delta whose base is in the pack, copied
	modeThin         // stored delta whose base the client has, copied
	modeMat          // inflated and deflated again
)

// Estimated memory per object: the record, and the map entry that finds it.
const (
	recBytes   = 112
	seenBytes  = 56
	chainBytes = 160 // an entry of a chain: its place in chains and in a path
)

// linkWork is what a link of a delta chain counts for in MaxDeltaWork, on top of
// its bytes. The plan and the store must count alike, or Write would stop at a
// limit that NewPlan accepted.
const linkWork = odb.LinkWork

// rec is the plan's record of one object, fixed size.
type rec struct {
	id      packfile.ID
	off     int64 // offset of the stored entry in its pack
	dataLen int64 // stored bytes after the entry header
	outOff  int64 // offset in the pack written
	size    uint64
	result  uint64
	crc     uint32
	base    int32 // record of the base of a delta in the pack, -1 if none
	pack    uint16
	depth   uint16
	hdrLen  uint8
	kind    uint8 // stored entry kind: 1 to 4, or odb.KindOfsDelta, odb.KindRefDelta
	typ     uint8 // object type
	mode    uint8
	state   uint8 // delta resolution: 0 new, 1 in progress, 2 done
	done    bool  // written
}

// Plan is a pack ready to be written. It holds the packs it reuses open until
// Write returns or Close is called. It is not safe for concurrent use: in
// particular, cancel the context of Write to stop it, and call Close once it
// has returned.
type Plan struct {
	src      Source
	lim      Limits
	ofs      bool
	recs     []rec
	order    []int32
	anchors  []*odb.Entry
	thinBase map[int32]packfile.ID
	stats    Stats
	used     bool
	closed   bool
	// closeEntry replaces (*odb.Entry).Close when set (tests only).
	closeEntry func(*odb.Entry) error
	// parseHaveTree replaces packfile.ParseObject when set (tests only).
	parseHaveTree func(packfile.Type, []byte) ([]packfile.Link, error)
}

// Stats describes the plan (and, after Write, the pack).
func (p *Plan) Stats() Stats { return p.stats }

// Len is the number of objects of the pack.
func (p *Plan) Len() int { return len(p.recs) }

// Plan.closeEntry is (*odb.Entry).Close unless a test sets it: closing a pack
// file the store opened does not fail otherwise, so the error Close reports
// cannot be produced from the outside. Request.parseHaveTree is likewise
// packfile.ParseObject, for the trees of the client's commits: ParseObject
// returns no link with an error today, so the rule that a tree which does not
// parse marks nothing cannot be shown otherwise. Both are per-plan fields, not
// package variables, so that two plans (or two tests) never share a seam.

// Close releases the packs the plan holds open. It is safe to call twice, and
// Write calls it.
func (p *Plan) Close() error {
	p.closed = true
	var first error
	for i, e := range p.anchors {
		if e == nil {
			continue
		}
		closeFn := p.closeEntry
		if closeFn == nil {
			closeFn = (*odb.Entry).Close
		}
		if err := closeFn(e); err != nil && first == nil {
			first = err
		}
		p.anchors[i] = nil
	}
	return first
}

func ctxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// hard reports an error that ends the plan even where a read failure is
// tolerated: a cancelled context, or a refusal of ours (a limit reached while
// recording what was read).
func hard(err error) bool {
	return ctxErr(err) || errors.Is(err, ErrRefused)
}

// refuse wraps err (a read failure, a limit) as a refusal; a context error is
// returned as it is, so that a cancelled request is not taken for a policy.
func refuse(what string, err error) error {
	if err == nil {
		return fmt.Errorf("%w: %s", ErrRefused, what)
	}
	if ctxErr(err) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", ErrRefused, what, err)
}

func limitErr(what string) error { return refuse(what, packfile.ErrLimit) }

type builder struct {
	ctx   context.Context
	src   Source
	lim   Limits
	p     *Plan
	seen  map[packfile.ID]int32 // record index, or -1: the client has it
	bytes int64
	tick  int
	packs map[packKey]uint16
	// chains has every stored delta met, and the packed entries they need down to
	// the one stored whole, in the plan or not.
	chains map[place]stored
	places map[packKey]int32 // the packs of chains
	// commitInfo is Request.CommitInfo.
	commitInfo func(packfile.ID) (packfile.ID, []packfile.ID, int64, bool)
}

func newBuilder(ctx context.Context, src Source, lim Limits, p *Plan) *builder {
	return &builder{ctx: ctx, src: src, lim: lim, p: p, seen: map[packfile.ID]int32{},
		packs: map[packKey]uint16{}, chains: map[place]stored{}, places: map[packKey]int32{}}
}

type packKey struct {
	name string
	sum  [20]byte
}

func (b *builder) charge(n int64) error {
	b.bytes += n
	if b.bytes > b.lim.MaxPlanBytes {
		return limitErr("plan memory exceeds MaxPlanBytes")
	}
	return nil
}

func (b *builder) check() error {
	b.tick++
	if b.tick&4095 == 0 {
		return b.ctx.Err()
	}
	return nil
}

// read returns an object for parsing, bounded by MaxObjectBytes.
func (b *builder) read(id packfile.ID) (packfile.Type, []byte, error) {
	var (
		t    packfile.Type
		data []byte
		err  error
	)
	if l, ok := b.src.(lender); ok {
		t, data, err = l.ReadLent(b.ctx, id, b.lim.MaxObjectBytes, nil)
	} else {
		t, data, err = b.src.Read(b.ctx, id, b.lim.MaxObjectBytes)
	}
	if err != nil {
		return 0, nil, err
	}
	if len(data) > b.lim.MaxObjectBytes {
		return 0, nil, packfile.ErrLimit
	}
	return t, data, nil
}

// markUnint records that the client has id.
func (b *builder) markUnint(id packfile.ID) (bool, error) {
	if _, ok := b.seen[id]; ok {
		return false, nil
	}
	if err := b.charge(seenBytes); err != nil {
		return false, err
	}
	b.seen[id] = -1
	return true, nil
}

// markTree marks a tree the client has, and everything under it. A tree that
// cannot be read only means that less is left out of the pack. A tree is marked,
// hence charged, before it goes on the stack: the stack never holds more than
// what was charged, however often a tree is named.
func (b *builder) markTree(root packfile.ID) error {
	fresh, err := b.markUnint(root)
	if err != nil || !fresh {
		return err
	}
	stack := []packfile.ID{root}
	for len(stack) > 0 {
		if err := b.check(); err != nil {
			return err
		}
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		t, data, err := b.read(id)
		if err != nil {
			if ctxErr(err) {
				return err
			}
			continue
		}
		if t != packfile.Tree {
			continue
		}
		parse := b.p.parseHaveTree
		if parse == nil {
			parse = packfile.ParseObject
		}
		links, err := parse(packfile.Tree, data)
		if err != nil {
			continue
		}
		for _, l := range links {
			fresh, err := b.markUnint(l.To)
			if err != nil {
				return err
			}
			if fresh && l.Want == packfile.Tree {
				stack = append(stack, l.To)
			}
		}
	}
	return nil
}

// stored says what the store does to read an object: the type at the end of its
// delta chain, the bytes resolving it goes through and the largest of them in
// one piece.
type stored struct {
	work uint64
	max  uint64
	typ  packfile.Type
	open bool // the chain is being followed, the rest is not known
}

// over is s seen from a delta of size bytes, with a result of result bytes, on
// top of it.
func (s stored) over(size, result uint64) stored {
	for _, n := range [...]uint64{size, result, linkWork} {
		if s.work += n; s.work < n {
			s.work = math.MaxUint64
		}
	}
	s.max = max(s.max, size, result)
	return s
}

func isDelta(kind int) bool { return kind == odb.KindOfsDelta || kind == odb.KindRefDelta }

// locate is Source.Locate, checked.
func (b *builder) locate(id packfile.ID) (*odb.Entry, error) {
	e, err := b.src.Locate(b.ctx, id)
	if err != nil {
		return nil, refuse("object "+id.String(), err)
	}
	if e.ID != id {
		e.Close()
		return nil, refuse("object "+id.String()+" located as another", packfile.ErrCorrupt)
	}
	return e, nil
}

// place is where an entry is stored: a pack, numbered in places, and an offset.
// Chains are followed from place to place and not from object to object, because
// that is what the store does: the base of an OFS_DELTA is the copy in the same
// pack, even when the store would look the object up in another one, where it may
// be stored at another depth.
type place struct {
	pack int32
	off  int64
}

func (b *builder) placeOf(e *odb.Entry) place {
	k := packKey{e.Pack, e.PackSum}
	n, ok := b.places[k]
	if !ok {
		n = int32(len(b.places))
		b.places[k] = n
	}
	return place{n, e.Offset}
}

func (b *builder) has(at place) bool {
	_, ok := b.chains[at]
	return ok
}

// whole is what reading an entry that is not a delta costs. A loose entry that
// claims to be a delta gets a type that add refuses.
func whole(e *odb.Entry) stored {
	return stored{typ: packfile.Type(e.Kind), work: e.Size, max: e.Size}
}

// base is Source.Base, checked.
func (b *builder) base(e *odb.Entry) (*odb.Entry, error) {
	n, err := b.src.Base(b.ctx, e)
	if err != nil {
		return nil, refuse("object "+e.BaseID.String()+", the base of "+e.ID.String(), err)
	}
	if n.ID != e.BaseID {
		n.Close()
		return nil, refuse("object "+e.BaseID.String()+" located as another", packfile.ErrCorrupt)
	}
	return n, nil
}

// chainOf follows the chain of a stored delta to its end. Every packed entry met
// is remembered, so one is followed once in a plan, whatever the number of
// chains it is part of.
func (b *builder) chainOf(first *odb.Entry) (stored, error) {
	type link struct {
		at           place
		size, result uint64
	}
	var path []link
	var end stored
	e := first
	defer func() {
		if e != first {
			e.Close()
		}
	}()
	at := b.placeOf(e)
	for {
		if err := b.check(); err != nil {
			return end, err
		}
		if e.Loose {
			end = whole(e)
			break
		}
		if s, ok := b.chains[at]; ok {
			if s.open {
				return end, refuse("the delta chain of object "+first.ID.String()+" goes round", packfile.ErrCorrupt)
			}
			end = s
			break
		}
		if err := b.charge(chainBytes); err != nil {
			return end, err
		}
		if !isDelta(e.Kind) {
			end = whole(e)
			b.chains[at] = end
			break
		}
		b.chains[at] = stored{open: true}
		path = append(path, link{at, e.Size, e.ResultSize})
		if e.Kind == odb.KindOfsDelta {
			// the place of the base is known: no need to read it again
			if next := (place{at.pack, e.BaseOffset}); b.has(next) {
				at = next
				continue
			}
		}
		n, err := b.base(e)
		if err != nil {
			return end, err
		}
		if e != first {
			e.Close()
		}
		e, at = n, b.placeOf(n)
	}
	for k := len(path) - 1; k >= 0; k-- {
		end = end.over(path[k].size, path[k].result)
		b.chains[path[k].at] = end
	}
	return end, nil
}

// typeOf is Source.Type, where an object that is missing is a refusal. It costs
// the source a walk of the whole chain: it is for what is not asked often.
func (b *builder) typeOf(id packfile.ID) (packfile.Type, error) {
	t, found, err := b.src.Type(b.ctx, id)
	if err != nil || !found {
		return 0, refuse("object "+id.String(), orErr(err, packfile.ErrNotFound))
	}
	return t, nil
}

// presizeAt is the plan size at which the records and the index are given room
// for the whole repository at once: a request for a few objects never gets
// there, a clone does, and growing both by doubling costs more than the walk.
var presizeAt = 1024

// countHinter is a Source that knows how many objects it holds.
type countHinter interface{ ObjectCountHint() int }

// presize makes room for the source's object count, never more than MaxObjects
// and never more than MaxPlanBytes would allow once charged.
func (b *builder) presize() {
	c, ok := b.src.(countHinter)
	if !ok {
		return
	}
	n := c.ObjectCountHint()
	if n > b.lim.MaxObjects {
		n = b.lim.MaxObjects
	}
	if n <= len(b.p.recs) || int64(n)*(recBytes+seenBytes) > b.lim.MaxPlanBytes-b.bytes {
		return
	}
	recs := make([]rec, len(b.p.recs), n)
	copy(recs, b.p.recs)
	b.p.recs = recs
	seen := make(map[packfile.ID]int32, n)
	for k, v := range b.seen {
		seen[k] = v
	}
	b.seen = seen
}

// add puts an object in the pack: it finds how it is stored, checks its type
// against want (0: any), and records it. An object already in the plan, or one
// the client has, is not added again (added is false).
func (b *builder) add(id packfile.ID, want packfile.Type) (idx int32, added bool, err error) {
	if i, ok := b.seen[id]; ok {
		if i >= 0 && want != 0 && packfile.Type(b.p.recs[i].typ) != want {
			return i, false, refuse(fmt.Sprintf("object %s is not a %s", id, want), packfile.ErrCorrupt)
		}
		return i, false, nil
	}
	if len(b.p.recs) >= b.lim.MaxObjects {
		return 0, false, limitErr("more than MaxObjects objects")
	}
	if err := b.charge(recBytes + seenBytes); err != nil {
		return 0, false, err
	}
	if len(b.p.recs) == presizeAt {
		b.presize()
	}
	e, err := b.locate(id)
	if err != nil {
		return 0, false, err
	}
	keep := false
	defer func() {
		if !keep {
			e.Close()
		}
	}()
	r := rec{id: id, base: -1, size: e.Size, result: e.ResultSize, kind: uint8(e.Kind)}
	switch e.Kind {
	case odb.KindCommit, odb.KindTree, odb.KindBlob, odb.KindTag:
		r.typ = uint8(e.Kind)
		r.result = e.Size
	case odb.KindOfsDelta, odb.KindRefDelta:
		s, err := b.chainOf(e)
		if err != nil {
			return 0, false, err
		}
		r.typ = uint8(s.typ)
	default:
		return 0, false, refuse("object "+id.String()+" has an unknown kind", packfile.ErrCorrupt)
	}
	if r.typ < 1 || r.typ > 4 || (want != 0 && packfile.Type(r.typ) != want) {
		return 0, false, refuse(fmt.Sprintf("object %s is not a %s", id, want), packfile.ErrCorrupt)
	}
	if e.Loose {
		r.mode = modeMat
		r.kind = r.typ
	} else {
		if e.HeaderLen <= 0 || e.HeaderLen > 64 || e.DataLen < 0 || e.Offset < 0 {
			return 0, false, refuse("object "+id.String()+" has a bad entry", packfile.ErrCorrupt)
		}
		k := packKey{e.Pack, e.PackSum}
		pi, ok := b.packs[k]
		if !ok {
			if len(b.p.anchors) >= 1<<16-1 {
				return 0, false, limitErr("too many packs")
			}
			pi = uint16(len(b.p.anchors))
			b.packs[k] = pi
			b.p.anchors = append(b.p.anchors, e)
			keep = true
		}
		r.pack, r.off, r.dataLen, r.hdrLen, r.crc = pi, e.Offset, e.DataLen, uint8(e.HeaderLen), e.CRC
		if isDelta(e.Kind) {
			r.mode = modeDelta
			r.base = -2 // to resolve
			if err := b.charge(72); err != nil {
				return 0, false, err
			}
			if b.p.thinBase == nil {
				b.p.thinBase = map[int32]packfile.ID{}
			}
			b.p.thinBase[int32(len(b.p.recs))] = e.BaseID
		} else {
			r.mode = modeFull
		}
	}
	i := int32(len(b.p.recs))
	b.p.recs = append(b.p.recs, r)
	b.seen[id] = i
	return i, true, nil
}

func orErr(err, def error) error {
	if err != nil {
		return err
	}
	return def
}

// resolve decides, for every stored delta, whether it is kept (its base is in
// the pack, or the client has it and the request is thin) or written whole,
// and how deep its chain is. It follows base links with an explicit stack, so a
// long chain or a cycle costs no recursion.
func (b *builder) resolve(thin bool) error {
	recs := b.p.recs
	maxDepth := uint16(b.lim.MaxDeltaDepth)
	var stack []int32
	for i := range recs {
		if err := b.check(); err != nil {
			return err
		}
		stack = stack[:0]
		cur := int32(i)
		for {
			r := &recs[cur]
			if r.state == 2 {
				break
			}
			if r.state == 1 {
				// cur is in progress, so it is the base of the top of the stack:
				// a cycle. Write the top whole.
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				b.whole(top)
				break
			}
			r.state = 1
			stack = append(stack, cur)
			if r.mode != modeDelta {
				stack = stack[:len(stack)-1]
				r.state, r.depth = 2, 0
				break
			}
			if r.base == -2 {
				bi, ok := b.seen[b.p.thinBase[cur]]
				switch {
				case ok && bi >= 0:
					r.base = bi
				case ok && thin:
					r.mode, r.base = modeThin, -1
				default:
					r.base = -1
				}
				if r.base == -1 {
					stack = stack[:len(stack)-1]
					r.state = 2
					if r.mode == modeThin {
						r.depth = 1
					} else {
						b.whole(cur)
					}
					break
				}
			}
			cur = r.base
		}
		for k := len(stack) - 1; k >= 0; k-- {
			n := stack[k]
			r := &recs[n]
			if d := recs[r.base].depth + 1; d > maxDepth {
				b.whole(n)
			} else {
				r.depth, r.state = d, 2
			}
		}
	}
	return nil
}

// whole makes record n an object that is inflated and deflated again.
func (b *builder) whole(n int32) {
	r := &b.p.recs[n]
	r.mode, r.base, r.depth, r.state = modeMat, -1, 0, 2
	delete(b.p.thinBase, n)
}

// finish orders the pack, totals what is reused, and applies the limits that
// need the whole plan.
func (b *builder) finish() error {
	p := b.p
	for _, t := range []packfile.Type{packfile.Commit, packfile.Tag, packfile.Tree, packfile.Blob} {
		for i := range p.recs {
			if packfile.Type(p.recs[i].typ) == t {
				p.order = append(p.order, int32(i))
			}
		}
	}
	work := uint64(b.lim.MaxDeltaWork) // what is left of it
	st := &p.stats
	st.Objects = len(p.recs)
	for i := range p.recs {
		r := &p.recs[i]
		switch r.typ {
		case uint8(packfile.Commit):
			st.Commits++
		case uint8(packfile.Tree):
			st.Trees++
		case uint8(packfile.Blob):
			st.Blobs++
		case uint8(packfile.Tag):
			st.Tags++
		}
		if r.mode == modeMat {
			if r.result > uint64(b.lim.MaxObjectBytes) {
				return limitErr("object " + r.id.String() + " exceeds MaxObjectBytes")
			}
			st.Materialised++
			st.MaterialisedBytes += int64(r.result)
			if isDelta(int(r.kind)) {
				a := p.anchors[r.pack]
				s := b.chains[place{b.places[packKey{a.Pack, a.PackSum}], r.off}]
				if s.max > uint64(b.lim.MaxObjectBytes) {
					return limitErr("the delta chain of object " + r.id.String() + " exceeds MaxObjectBytes")
				}
				if s.work > work {
					return limitErr("delta work exceeds MaxDeltaWork")
				}
				work -= s.work
				// The source has limits of its own (the length of a chain), and
				// Write is too late to meet them. The walk this costs is paid for
				// by the work just counted.
				t, err := b.typeOf(r.id)
				if err != nil {
					return err
				}
				if uint8(t) != r.typ {
					return refuse("object "+r.id.String()+" has two types", packfile.ErrCorrupt)
				}
			}
			continue
		}
		st.Reused++
		st.ReusedBytes += int64(r.hdrLen) + r.dataLen
		if r.mode != modeFull {
			st.ReusedDelta++
		}
		if r.mode == modeThin {
			st.ThinRef++
		}
	}
	if m := b.lim.MinReuseRatio; m > 0 && st.Objects > 0 {
		total := st.ReusedBytes + st.MaterialisedBytes
		if total > 0 && float64(st.ReusedBytes) < m*float64(total) {
			return refuse(fmt.Sprintf("only %d of %d bytes are reused", st.ReusedBytes, total), packfile.ErrLimit)
		}
	}
	return nil
}

// NewPlan reads what the request reaches and decides how each object is
// written. Every refusal of the plan is returned here, wrapping ErrRefused,
// before Write has produced a byte; the package doc says what Write can still
// fail for.
func NewPlan(ctx context.Context, src Source, req Request) (*Plan, error) {
	lim, err := req.Limits.norm()
	if err != nil {
		return nil, err
	}
	p := &Plan{src: src, lim: lim, ofs: req.OfsDelta, parseHaveTree: req.parseHaveTree}
	b := newBuilder(ctx, src, lim, p)
	b.commitInfo = req.CommitInfo
	if err := b.build(req); err != nil {
		p.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (b *builder) build(req Request) error {
	commits, trees, blobs, tags, err := b.wants(req.Want)
	if err != nil {
		return err
	}
	haves, err := b.haves(req.Have)
	if err != nil {
		return err
	}
	interesting, err := b.walkCommits(commits, haves)
	if err != nil {
		return err
	}
	for _, c := range interesting {
		if _, _, err := b.add(c.id, packfile.Commit); err != nil {
			return err
		}
	}
	for _, t := range tags {
		if _, _, err := b.add(t, packfile.Tag); err != nil {
			return err
		}
	}
	roots := trees
	for _, c := range interesting {
		roots = append(roots, c.tree)
	}
	for _, r := range roots {
		if err := b.walkTree(r); err != nil {
			return err
		}
	}
	for _, bl := range blobs {
		if _, _, err := b.add(bl, packfile.Blob); err != nil {
			return err
		}
	}
	if req.IncludeTag && req.TagRefs != nil {
		var terr error
		req.TagRefs(func(tag, peeled packfile.ID) bool {
			if i, ok := b.seen[peeled]; !ok || i < 0 {
				return true
			}
			terr = b.addTagChain(tag)
			return terr == nil
		})
		if terr != nil {
			return terr
		}
	}
	if err := b.resolve(req.Thin); err != nil {
		return err
	}
	return b.finish()
}

// addTagChain adds a tag and the tags it points to, as include-tag does.
func (b *builder) addTagChain(tag packfile.ID) error {
	for hops := 0; hops < maxTagHops; hops++ {
		_, added, err := b.add(tag, packfile.Tag)
		if err != nil {
			return err
		}
		if !added {
			return nil
		}
		next, want, err := b.tagTarget(tag)
		if err != nil {
			return err
		}
		if want != packfile.Tag {
			return nil
		}
		tag = next
	}
	return limitErr("tag chain too long")
}
