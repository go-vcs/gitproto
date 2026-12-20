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
	chainBytes = 160 // a delta of a chain: its place in chains and in a path
)

// linkWork is what a link of a delta chain counts for in MaxDeltaWork, on top of
// its bytes: finding the entry and reading its header.
const linkWork = 64

// maxCycles bounds the cycles of stored deltas a plan meets. Repacking leaves a
// few at most.
const maxCycles = 1024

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
}

// Stats describes the plan (and, after Write, the pack).
func (p *Plan) Stats() Stats { return p.stats }

// Len is the number of objects of the pack.
func (p *Plan) Len() int { return len(p.recs) }

// Close releases the packs the plan holds open. It is safe to call twice, and
// Write calls it.
func (p *Plan) Close() error {
	p.closed = true
	var first error
	for i, e := range p.anchors {
		if e == nil {
			continue
		}
		if err := e.Close(); err != nil && first == nil {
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
	// chains has every stored delta met: those of the pack, and the bases they
	// need that are not in it.
	chains map[packfile.ID]stored
	cycles int
}

func newBuilder(ctx context.Context, src Source, lim Limits, p *Plan) *builder {
	return &builder{ctx: ctx, src: src, lim: lim, p: p, seen: map[packfile.ID]int32{},
		packs: map[packKey]uint16{}, chains: map[packfile.ID]stored{}}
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
	t, data, err := b.src.Read(b.ctx, id, b.lim.MaxObjectBytes)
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
		links, err := packfile.ParseObject(packfile.Tree, data)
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

// chainOf follows the chain of a stored delta to its end. Every delta met is
// remembered, so a delta is followed once in a plan, whatever the number of
// chains it is part of.
func (b *builder) chainOf(e *odb.Entry) (stored, error) {
	if s, ok := b.chains[e.ID]; ok {
		return s, nil
	}
	type link struct {
		id           packfile.ID
		size, result uint64
	}
	var path []link
	var end stored
	for {
		if err := b.check(); err != nil {
			return end, err
		}
		if err := b.charge(chainBytes); err != nil {
			return end, err
		}
		b.chains[e.ID] = stored{open: true}
		path = append(path, link{e.ID, e.Size, e.ResultSize})
		base := e.BaseID
		if s, ok := b.chains[base]; ok {
			end = s
			if s.open {
				// Two packs may each hold a delta of an object of the other, and
				// the store reads a whole copy from a third place. Only it knows,
				// and what that copy costs is not in work: hence the cap.
				if b.cycles++; b.cycles > maxCycles {
					return end, limitErr("too many cycles of stored deltas")
				}
				t, err := b.typeOf(base)
				if err != nil {
					return end, err
				}
				end = stored{typ: t}
			}
			break
		}
		if i, ok := b.seen[base]; ok && i >= 0 {
			r := &b.p.recs[i] // not a delta: it would be in chains
			end = stored{typ: packfile.Type(r.typ), work: r.result, max: r.result}
			break
		}
		var err error
		if e, err = b.locate(base); err != nil {
			return end, err
		}
		e.Close() // only its description is used
		if !isDelta(e.Kind) {
			end = stored{typ: packfile.Type(e.Kind), work: e.Size, max: e.Size}
			break
		}
	}
	for k := len(path) - 1; k >= 0; k-- {
		end = end.over(path[k].size, path[k].result)
		b.chains[path[k].id] = end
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
				s := b.chains[r.id]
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
	p := &Plan{src: src, lim: lim, ofs: req.OfsDelta}
	b := newBuilder(ctx, src, lim, p)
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
