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
	typeEntryBytes    = 48 // map[ID]Type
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
// st is trusted to have its closure present (the Store invariant). It is
// stricter than git in one way: it checks the links of every object the pack
// carries, not only those reachable from a tip, so a pack with a dangling
// object is refused too.
//
// ErrNotConnected names the first missing object; a type mismatch wraps
// ErrCorrupt. Lookups in st are made once per distinct id, so their number is
// bounded by the pack's MaxLinks plus the tips.
func CheckConnectivity(ctx context.Context, res *Result, st Store, tips []Tip) error {
	ctx, release, err := res.begin(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := res.alive(ctx); err != nil {
		return err
	}
	// The store answers kept below are at most one per link and per tip: they
	// are charged for that many before the table grows, to the push's budget.
	charged := (int64(len(res.Links)) + int64(len(tips))) * typeEntryBytes
	if err := res.ix.b.chargeLive(charged); err != nil {
		return err
	}
	defer res.ix.b.releaseLive(charged)
	seen := map[ID]Type{} // store answers; 0 means absent
	typeOf := func(id ID) (Type, bool, error) {
		if t, ok := res.Types[id]; ok {
			return t, true, nil
		}
		if t, ok := seen[id]; ok {
			return t, t != 0, nil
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
			t = 0
		}
		seen[id] = t
		return t, ok, nil
	}
	check := func(id ID, want Type, what string) error {
		t, ok, err := typeOf(id)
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
		if err := check(tip.ID, tip.Want, "ref tip"); err != nil {
			return err
		}
		if i%1024 == 0 {
			if err := res.alive(ctx); err != nil {
				return err
			}
		}
	}
	for i, l := range res.Links {
		if err := check(l.To, l.Want, "referenced object"); err != nil {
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
