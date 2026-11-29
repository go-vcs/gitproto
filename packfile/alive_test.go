package packfile

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{}, &testHooks{alive: func() error { count.calls++; return nil }})
	if err != nil || res == nil {
		t.Fatalf("the accepted call: %v", err)
	}
	if count.calls < 20 {
		t.Fatalf("only %d context checks: the scenario does not reach them", count.calls)
	}
	for k := 1; k <= count.calls; k++ {
		c := &flakyCtx{Context: context.Background(), k: k}
		res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{}, &testHooks{alive: c.Err})
		if !errors.Is(err, context.Canceled) || res != nil {
			t.Errorf("cancellation at check %d of %d: err %v, result %v", k, count.calls, err, res != nil)
		}
	}
}

// A store that holds none of the received objects costs no replay: the call
// charges what it charges without a store.
func TestNoStoreMatchCostsNoReplay(t *testing.T) {
	var p packBuilder
	base := p.blob(pattern(3000, 4))
	p.ofs(base, []byte("x"))
	p.blob(pattern(900, 5))
	pack := fastPack(p.objs)
	charged := func(st Store) int64 {
		var b *budget
		hooks := &testHooks{budget: func(x *budget) { b = x }}
		if res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, Limits{}, hooks); err != nil || res == nil {
			t.Fatalf("index: %v", err)
		}
		return b.inflated
	}
	if with, without := charged(mapStore{}), charged(nil); with != without {
		t.Errorf("charged %d bytes with an unrelated store, %d without one", with, without)
	}
}

// The results the deltas announce are added up as the pack is read: a pack whose
// announced total is past MaxTotalBytes is refused before any delta is inflated.
func TestAnnouncedTotalIsRefusedBeforeInflating(t *testing.T) {
	var p packBuilder
	base := p.blob(pattern(1000, 6))
	for i := 0; i < 3; i++ { // each announces 150000 bytes, in a few bytes
		p.add(pobj{typ: typeOfsDelta, base: base, data: copyDelta(1000, 0, 1000, 150)}, nil, 3)
	}
	for i := 0; i < 300; i++ {
		p.blob(pattern(1000, 100+i))
	}
	pack := fastPack(p.objs)
	src := &countingReader{r: bytes.NewReader(pack)}
	res, err := indexWith(context.Background(), src, t.TempDir(), nil, Limits{MaxTotalBytes: 400000}, &testHooks{})
	if !errors.Is(err, ErrLimit) || res != nil {
		t.Fatalf("err %v, result %v", err, res != nil)
	}
	if src.n > len(pack)/4 {
		t.Errorf("%d of %d bytes were read before the announced total was refused", src.n, len(pack))
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}
