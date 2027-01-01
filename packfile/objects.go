package packfile

import (
	"context"
	"errors"
)

// Walk calls fn once for every object of the indexed pack (thin bases
// appended from the store included), with its id, its type and its content,
// deltas resolved. The ids and types are the ones Index verified; the content
// is inflated again from the stored pack, bounded by the Limits Index ran
// with. data is only valid during the call: fn must copy what it keeps. An
// error from fn stops the walk and is returned.
//
// A Walk is part of the push that Index began: it draws on the SAME budget
// (what it inflates and holds is charged to Index's MaxTotalBytes and
// MaxLiveBytes, on top of what Index charged: size them for Index and the
// walks that follow) and runs under the SAME deadline (Index's start plus
// Limits.Timeout), whatever ctx says. There is no way to walk with a budget of
// one's own: a fresh one per call let five walks deliver 47 MB beyond an
// exhausted MaxTotalBytes. A Result is not for concurrent use; a call made
// while another is running returns ErrBusy.
//
// This is the "stream in, verified objects out" form of the indexer: a
// consumer that keeps objects in memory or in its own cache (rather than as a
// pack and idx on disk) calls Index into a scratch directory, then Walk.
func (r *Result) Walk(ctx context.Context, fn func(id ID, t Type, data []byte) error) error {
	ctx, release, err := r.begin(ctx)
	if err != nil {
		return err
	}
	defer release()
	return r.replayLocked(ctx, fn)
}

// replayLocked is Walk on a Result already taken.
func (r *Result) replayLocked(ctx context.Context, fn func(id ID, t Type, data []byte) error) error {
	f, err := openPack(r.PackPath)
	if err != nil {
		return err
	}
	defer f.Close()
	v := *r.ix
	v.ctx, v.f, v.visit, v.zr, v.br, v.stack = ctx, f, fn, nil, nil, nil
	if err := v.replay(fn); err != nil {
		return err
	}
	// The checks between objects do not see a deadline that passed while the
	// last object was being delivered, or before a walk of no object began:
	// this one reports it. It asks the context, whose timer can fire a little
	// after the deadline, so a walk that ends in that gap still returns nil.
	return v.aliveCheck()
}

// begin takes the Result for one call: it refuses a second at the same time,
// and bounds ctx by the push's deadline. release gives both back.
func (r *Result) begin(ctx context.Context) (context.Context, func(), error) {
	if r.ix == nil {
		return nil, nil, errors.New("packfile: Result not made by Index")
	}
	if !r.busy.CompareAndSwap(false, true) {
		return nil, nil, ErrBusy
	}
	ctx, cancel := context.WithDeadline(ctx, r.ix.deadline)
	return ctx, func() { cancel(); r.busy.Store(false) }, nil
}

// replay calls fn for every object of the entry table, deltas resolved, from
// the pack file ix.f.
func (v *indexer) replay(fn func(id ID, t Type, data []byte) error) error {
	// Everything a replay charges to the shared budget is given back when it
	// ends, on whatever path: an error of fn, a deadline or a refusal leaves
	// the buffers of the frames and of the object in hand charged otherwise,
	// and the next Walk draws on what is left. The Result's own tables were
	// charged before the replay and stay.
	live0 := v.b.live
	defer func() { v.b.live = live0 }()
	defer v.releaseStack()
	for i := range v.ents {
		if v.ents[i].delta != 0 {
			continue
		}
		if err := v.aliveCheck(); err != nil {
			return err
		}
		data, err := v.whole(int32(i))
		if err != nil {
			return err
		}
		if err := fn(v.ents[i].id, v.ents[i].typ, data); err != nil {
			return err
		}
		if err := v.walk(int32(i), v.ents[i].typ, data); err != nil {
			return err
		}
	}
	return nil
}
