package packfile

import (
	"context"
)

// Walk calls fn once for every object of the indexed pack (thin bases
// appended from the store included), with its id, its type and its content,
// deltas resolved. The ids and types are the ones Index verified; the content
// is inflated again from the stored pack, bounded by the Limits Index ran
// with. data is only valid during the call: fn must copy what it keeps. An
// error from fn stops the walk and is returned.
//
// This is the "stream in, verified objects out" form of the indexer: a
// consumer that keeps objects in memory or in its own cache (rather than as a
// pack and idx on disk) calls Index into a scratch directory, then Walk.
func (r *Result) Walk(ctx context.Context, fn func(id ID, t Type, data []byte) error) error {
	f, err := openPack(r.PackPath)
	if err != nil {
		return err
	}
	defer f.Close()
	v := *r.ix
	// The tables belong to the Result and were charged by Index; this walk is
	// its own call, with a budget of its own for what it inflates and holds.
	v.ctx, v.f, v.visit, v.zr, v.br, v.b = ctx, f, fn, nil, nil, newBudget(v.lim)
	return v.replay(fn)
}

// replay calls fn for every object of the entry table, deltas resolved, from
// the pack file ix.f.
func (v *indexer) replay(fn func(id ID, t Type, data []byte) error) error {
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
		if err := v.walk(int32(i), v.ents[i].typ, data, 0); err != nil {
			return err
		}
	}
	return nil
}
