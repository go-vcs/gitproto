package packfile

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotConnected: an object of the push refers to one that is neither in the
// pack nor in the store, or a ref tip is absent.
var ErrNotConnected = errors.New("packfile: object missing, the push is not connected")

// ErrUnreferenced: the pack carries an object that no ref tip reaches.
var ErrUnreferenced = errors.New("packfile: the pack carries an object no ref reaches")

// CheckReferenced refuses a pack that carries an object no tip reaches
// through the pack's own objects (the bases a thin pack was completed with
// excepted). A client sends only what its refs need, so such an object is
// ballast: a hostile push could otherwise fill a store with large unrelated
// objects that a connectivity check, which only looks at links, lets through.
// Call it before anything of the pack is kept, together with CheckConnectivity.
//
// The check's own tables (the adjacency map, the visited set, the stack) are
// charged, before they are made, to the push's own budget (the one Index
// charged: what Index still holds, the types and links of the Result, counts
// against the same MaxLiveBytes) in proportion to what the pack holds, and
// given back when the check returns. The check runs under the push's deadline
// (Index's start plus Limits.Timeout) whatever ctx says, and one at a time with
// Walk and the other check (ErrBusy). A push whose tables would not fit is
// refused with ErrLimit, never answered partly.
func CheckReferenced(ctx context.Context, res *Result, tips []Tip) error {
	ctx, release, err := res.begin(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := res.alive(ctx); err != nil {
		return err
	}
	b := res.ix.b
	n, l := int64(len(res.Types)), int64(len(res.Links))
	charged := n*(adjEntryBytes+visitedEntryBytes+2*idBytes) + l*2*idBytes
	if err := b.chargeLive(charged); err != nil {
		return err
	}
	defer b.releaseLive(charged) // the tables are garbage when the check returns
	out := make(map[ID][]ID, len(res.Types))
	for _, l := range res.Links {
		if _, in := res.Types[l.To]; in {
			out[l.From] = append(out[l.From], l.To)
		}
	}
	seen := make(map[ID]bool, len(res.Types))
	var stack []ID
	for _, b := range res.Bases {
		seen[b] = true
	}
	push := func(id ID) {
		if _, in := res.Types[id]; in && !seen[id] {
			seen[id] = true
			stack = append(stack, id)
		}
	}
	for _, t := range tips {
		push(t.ID)
	}
	for n := 0; len(stack) > 0; n++ {
		if n%4096 == 0 {
			if err := res.alive(ctx); err != nil {
				return err
			}
		}
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, to := range out[id] {
			push(to)
		}
	}
	for id := range res.Types {
		if !seen[id] {
			return fmt.Errorf("%w: %s", ErrUnreferenced, id)
		}
	}
	return nil
}

// Bytes the checks charge per element, rounded up from a map entry (key,
// value, bucket overhead): the charge must never be below what is allocated.
const (
	idBytes           = 20
	adjEntryBytes     = 96 // map[ID][]ID: key, slice header, overhead
	visitedEntryBytes = 48 // map[ID]bool
	// seenEntryBytes is what one store answer costs in CheckConnectivity's
	// map[ID]Type, which grows by doubling: the table it ends with RETAINS up to
	// 52.5 bytes per entry (measured with 1000 to 200000 entries, Go 1.27), and
	// the tables it allocated on the way add up to 105.0 bytes per entry, the
	// two being what is held at once while it grows, at most. The charge is the
	// larger one, rounded up (TestConnectivityChargeCoversItsStoreTable).
	seenEntryBytes = 112
)

// alive is the question "may the check go on?", asked at each of its loops; the
// tests answer it themselves to cancel at one place in turn. ctx is the one
// begin returned, bounded by the push's deadline.
func (r *Result) alive(ctx context.Context) error {
	if h := r.ix.hooks; h != nil && h.alive != nil {
		if err := h.alive(); err != nil {
			return err
		}
	}
	return ctxError(ctx)
}

// Tip is a ref's new value.
type Tip struct {
	ID ID
	// Want is the type the ref requires (Commit for refs/heads/*), or 0.
	Want Type
}

// CheckConnectivity is the connectivity check a receiving server runs before
// it publishes refs, as `git receive-pack` does with receive.fsckObjects and
// `rev-list --objects --not --all`: after the push, the closure of every tip
// must be present.
//
// Every link of every object of the pack (commit tree and parents, tag target,
// tree entries other than gitlinks) must resolve to an object of the pack or of
// st, with the type the referrer requires, and every tip must exist with the
// type it requires. The pack's own objects were parsed by Index; an object of
// st is trusted to have its closure present (the Store invariant: every object
// the store holds is connected, as git assumes of what a ref reaches). It is
// stricter than git in one way: it checks the links of every object the pack
// carries, not only those reachable from a tip, so a pack with a dangling
// object is refused too. It is laxer than git in one way: git walks from the
// tip down to what the refs reach (`--not --all`), so it also finds the hole of
// a dangling object of the repository (one that no ref reaches and whose closure
// is incomplete); this check stops at "the store holds it" and accepts a push
// that links to such an object. The walk of the whole store that would close
// the difference is not made.
//
// ErrNotConnected names the first missing object; a type mismatch, and a store
// answer that is not one of the four object types, wrap ErrCorrupt. Lookups in
// st are made once per distinct link target and once per tip, so their number is
// bounded by the pack's MaxLinks plus the tips.
func CheckConnectivity(ctx context.Context, res *Result, st Store, tips []Tip) error {
	ctx, release, err := res.begin(ctx)
	if err != nil {
		return err
	}
	defer release()
	return res.linkCheck(ctx, st, tips)
}

// linkCheck is CheckConnectivity on a Result already taken.
func (res *Result) linkCheck(ctx context.Context, st Store, tips []Tip) error {
	if err := res.alive(ctx); err != nil {
		return err
	}
	// The store's answers about the links are kept so that a target is asked for
	// once. An absent answer is never kept: the check ends on the first object
	// that is missing, so an absent id is asked for once anyway. A tip's answer is
	// not kept either: the tips are the caller's, one lookup each (a mirror push
	// has 100 000 of them on a tiny pack), and keeping them would charge the push
	// for a table nothing reads again but a link to the same object. Each kept
	// answer is charged to the push's budget before it is stored, at
	// seenEntryBytes, and all of them are given back when the check returns.
	var charged int64
	defer func() { res.ix.b.releaseLive(charged) }()
	seen := map[ID]Type{}
	typeOf := func(id ID, keep bool) (Type, bool, error) {
		if t, ok := res.Types[id]; ok {
			return t, true, nil
		}
		if t, ok := seen[id]; ok {
			return t, true, nil
		}
		if st == nil {
			return 0, false, nil
		}
		t, ok, err := st.Type(ctx, id)
		// A lookup that returns after the context ended is not an answer: a
		// store that ignores ctx must not turn an expired deadline into
		// "connected".
		if cerr := ctxError(ctx); cerr != nil {
			return 0, false, cerr
		}
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, nil
		}
		// A store that holds an object holds one of the four types: anything else
		// is a broken store, not an object that is present.
		if t < Commit || t > Tag {
			return 0, false, corrupt("the store answers %s for %s", t, id)
		}
		if !keep {
			return t, true, nil
		}
		if err := res.ix.b.chargeLive(seenEntryBytes); err != nil {
			return 0, false, err
		}
		charged += seenEntryBytes
		seen[id] = t
		return t, true, nil
	}
	check := func(id ID, want Type, what string, keep bool) error {
		t, ok, err := typeOf(id, keep)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s %s", ErrNotConnected, what, id)
		}
		if want != 0 && t != want {
			return corrupt("%s %s is a %s, a %s is required", what, id, t, want)
		}
		return nil
	}
	for i, tip := range tips {
		if err := check(tip.ID, tip.Want, "ref tip", false); err != nil {
			return err
		}
		if i%1024 == 0 {
			if err := res.alive(ctx); err != nil {
				return err
			}
		}
	}
	for i, l := range res.Links {
		if err := check(l.To, l.Want, "referenced object", true); err != nil {
			return err
		}
		if i%4096 == 0 {
			if err := res.alive(ctx); err != nil {
				return err
			}
		}
	}
	// Never "connected" on a context that has ended.
	return res.alive(ctx)
}
