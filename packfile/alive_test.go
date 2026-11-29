package packfile

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// flakyCtx reports a cancellation on exactly one call of Err (the k-th) and none
// on the others, so a call that stops answering "alive?" at one place is not
// rescued by the places after it.
type flakyCtx struct {
	context.Context
	k, calls int
}

func (c *flakyCtx) Err() error {
	c.calls++
	if c.calls == c.k {
		return context.Canceled
	}
	return nil
}

// aliveScenario is a small pack that goes through every loop that must check the
// context: the entries, the compare with the store, the deltas, the replay.
func aliveScenario() ([]byte, Store) {
	st := mapStore{}
	var p packBuilder
	base := p.blob(pattern(3000, 1))
	o1 := p.ofs(base, []byte("one"))
	p.ofs(o1, []byte("two"))
	r1 := p.ref(base, []byte("three"))
	p.ref(r1, []byte("four"))
	p.thin(st, pattern(2000, 2), []byte("thin"))
	held := pattern(500, 3)
	st.add(Blob, held)
	p.blob(held) // an object the store holds: the compare replays it
	return fastPack(p.objs), st
}

// Whichever place stops answering, the call must say so: the context is
// reported cancelled once, at each of its checks in turn.
func TestEveryContextCheckIsHonoured(t *testing.T) {
	pack, st := aliveScenario()
	count := &flakyCtx{Context: context.Background()}
	res, err := indexWith(count, bytes.NewReader(pack), t.TempDir(), st, Limits{}, &testHooks{})
	if err != nil || res == nil {
		t.Fatalf("the accepted call: %v", err)
	}
	for k := 1; k <= count.calls; k++ {
		c := &flakyCtx{Context: context.Background(), k: k}
		res, err := indexWith(c, bytes.NewReader(pack), t.TempDir(), st, Limits{}, &testHooks{})
		if !errors.Is(err, context.Canceled) || res != nil {
			t.Errorf("cancellation at check %d of %d: err %v, result %v", k, count.calls, err, res != nil)
		}
	}
}
