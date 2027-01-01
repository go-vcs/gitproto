package packfile

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

var errFault = errors.New("injected fault")

// faultScenario is an accepted push that goes through every part of the walk:
// refs to a tag, a tree and a blob besides the branch, a history with a merge,
// and tips that are a tag, a tree and a blob.
func faultScenario() *scenario {
	s := newScenario()
	m := s.store
	f := m.add(Blob, []byte("f"))
	sub := m.tree(map[string]treeRef{"f": file(f)})
	t0 := m.tree(map[string]treeRef{"d": dir(sub), "f": file(f)})
	c0 := m.commit(t0, 100)
	c1 := m.commit(t0, 110, c0)
	side := m.commit(m.tree(map[string]treeRef{"g": file(f)}), 115, c0)
	head := m.commit(t0, 120, c1)
	tag := func(mm mapStore, to ID, typ string) ID {
		return mm.add(Tag, fmt.Appendf(nil, "object %s\ntype %s\ntag t\ntagger a <a@e> 1 +0000\n\nm\n", to, typ))
	}
	loneBlob := m.add(Blob, []byte("lone"))
	loneTree := m.tree(map[string]treeRef{"l": dir(sub)})
	s.refs["refs/heads/main"] = head
	s.refs["refs/heads/side"] = side
	s.refs["refs/tags/a"] = tag(m, c1, "commit")
	s.refs["refs/tags/b"] = loneBlob
	s.refs["refs/tags/c"] = loneTree
	s.refs["refs/tags/d"] = tag(m, missingID(1), "commit") // vouches for nothing

	p := s.push
	nf := p.add(Blob, []byte("new"))
	nsub := p.tree(map[string]treeRef{"f": file(f), "n": file(nf)})
	n1 := p.commit(p.tree(map[string]treeRef{"d": dir(nsub), "f": file(f)}), 130, head)
	n2 := p.commit(p.tree(map[string]treeRef{"d": dir(sub), "f": file(nf)}), 140, head)
	merge := p.commit(p.tree(map[string]treeRef{"d": dir(nsub), "f": file(nf)}), 150, n1, n2, side)
	s.tips = []Tip{
		{tag(p, merge, "commit"), 0},
		{p.tree(map[string]treeRef{"x": dir(nsub)}), 0},
		{p.add(Blob, []byte("tip blob")), 0},
	}
	return s
}

// faultStore fails its n-th call of one method.
type faultStore struct {
	mapStore
	types, reads     int
	failType, failRd int
}

func (s *faultStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	if s.types++; s.types == s.failType {
		return 0, false, errFault
	}
	return s.mapStore.Type(ctx, id)
}

func (s *faultStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	if s.reads++; s.reads == s.failRd {
		return 0, nil, errFault
	}
	return s.mapStore.Read(ctx, id, max)
}

// Every failure of the store, of the context and of the budget, at whichever
// call it happens, fails the check: none is swallowed.
func TestReachableFaults(t *testing.T) {
	s := faultScenario()
	res := mustIndex(t, s.pack(), s.store, Limits{})
	for _, mode := range []ReachMode{ReachFull, ReachIncremental} {
		run := func(st Store, hooks *testHooks) (err error) {
			res.ix.hooks = hooks
			defer func() {
				res.ix.hooks = nil
				if p := recover(); p != nil {
					t.Errorf("%v: panic: %v", mode, p)
				}
			}()
			_, err = CheckReachable(context.Background(), res, st, s.refValues(), s.tips, ReachOptions{Mode: mode})
			return err
		}
		count := &faultStore{mapStore: s.store}
		alive, charges := 0, 0
		if err := run(count, &testHooks{
			alive:  func() error { alive++; return nil },
			budget: func(b *budget) { b.inject = func() bool { charges++; return false } },
		}); err != nil {
			t.Fatalf("%v: %v", mode, err)
		}
		if count.types == 0 || count.reads == 0 || alive < 3 || charges == 0 {
			t.Fatalf("%v: nothing to inject: %d %d %d %d", mode, count.types, count.reads, alive, charges)
		}
		for n := 1; n <= count.types; n++ {
			if err := run(&faultStore{mapStore: s.store, failType: n}, nil); !errors.Is(err, errFault) {
				t.Errorf("%v: Type call %d failing: %v", mode, n, err)
			}
		}
		for n := 1; n <= count.reads; n++ {
			if err := run(&faultStore{mapStore: s.store, failRd: n}, nil); !errors.Is(err, errFault) {
				t.Errorf("%v: Read call %d failing: %v", mode, n, err)
			}
		}
		for n := 1; n <= alive; n++ {
			i := 0
			err := run(s.store, &testHooks{alive: func() error {
				if i++; i == n {
					return errFault
				}
				return nil
			}})
			if !errors.Is(err, errFault) {
				t.Errorf("%v: deadline look %d failing: %v", mode, n, err)
			}
		}
		for n := 1; n <= charges; n++ {
			i := 0
			err := run(s.store, &testHooks{budget: func(b *budget) {
				b.inject = func() bool { i++; return i == n }
			}})
			if !errors.Is(err, ErrLimit) {
				t.Errorf("%v: charge %d refused: %v", mode, n, err)
			}
		}
	}
}

// The walk looks at the deadline at its first step, then one step in 1024.
func TestReachableDeadlineLooks(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	looks := 0
	res.ix.hooks = &testHooks{alive: func() error { looks++; return nil }}
	r := &reach{ctx: context.Background(), res: res}
	for range 2049 {
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
	}
	if looks != 3 {
		t.Fatalf("%d looks in 2049 steps", looks)
	}
}

// onceStore runs f in place of the store's answer about id.
type onceStore struct {
	mapStore
	id    ID
	calls int
	f     func() (Type, bool, error)
}

func (s *onceStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	if id == s.id {
		s.calls++
		return s.f()
	}
	return s.mapStore.Type(ctx, id)
}

// refuse runs a check that must fail, and turns a panic into a failure.
func refuse(t *testing.T, name string, want error, check func() error) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("%s: panic: %v", name, p)
		}
	}()
	if err := check(); !errors.Is(err, want) {
		t.Errorf("%s: %v, want %v", name, err, want)
	}
}

func TestReachableGuards(t *testing.T) {
	ctx := context.Background()
	s := faultScenario()
	res := mustIndex(t, s.pack(), s.store, Limits{})
	check := func(ctx context.Context, res *Result, st Store, refs []ID, tips []Tip, o ReachOptions) error {
		_, err := CheckReachable(ctx, res, st, refs, tips, o)
		return err
	}
	one := []ID{missingID(9)}

	for _, o := range []ReachOptions{{Mode: ReachAuto + 1}, {MaxWorkBytes: -1}, {MaxLiveBytes: -1}} {
		if err := check(ctx, res, s.store, s.refValues(), s.tips, o); err == nil {
			t.Errorf("%+v accepted", o)
		}
	}
	// A push that sets no ref reads nothing, not even the refs.
	if err := check(ctx, res, s.store, one, nil, ReachOptions{}); err != nil {
		t.Errorf("no tips: %v", err)
	}
	// A ref that names nothing, with and without a store.
	refuse(t, "missing ref", ErrNotConnected, func() error {
		return check(ctx, res, s.store, one, s.tips, ReachOptions{})
	})
	inPack := mustIndex(t, buildPack(pobj{typ: int(Blob), data: []byte("alone")}), nil, Limits{})
	refuse(t, "no store", ErrNotConnected, func() error {
		return check(ctx, inPack, nil, one, []Tip{{blobID([]byte("alone")), 0}}, ReachOptions{})
	})
	refuse(t, "no store, a tree asked", ErrNotConnected, func() error {
		r := &reach{ctx: ctx, res: inPack, b: &budget{maxInfl: 1, maxLive: 1}}
		_, _, err := r.content(missingID(9), Tree)
		return err
	})
	// The store answers a type that is none.
	for _, bad := range []Type{0, Tag + 1} {
		st := &onceStore{mapStore: s.store, id: one[0], f: func() (Type, bool, error) { return bad, true, nil }}
		refuse(t, "type "+bad.String(), ErrCorrupt, func() error {
			return check(ctx, res, st, one, s.tips, ReachOptions{})
		})
	}
	// The context ends inside the store, whatever the store answers.
	cctx, cancel := context.WithCancel(ctx)
	st := &onceStore{mapStore: s.store, id: one[0], f: func() (Type, bool, error) {
		cancel()
		return 0, false, errFault
	}}
	refuse(t, "cancelled in the store", context.Canceled, func() error {
		return check(cctx, res, st, one, s.tips, ReachOptions{})
	})
	// The store is asked for a type once.
	blob := s.store.add(Blob, []byte("asked once"))
	once := &onceStore{mapStore: s.store, id: blob, f: func() (Type, bool, error) { return Blob, true, nil }}
	if err := check(ctx, res, once, []ID{blob, blob, blob}, s.tips, ReachOptions{}); err != nil || once.calls != 1 {
		t.Errorf("asked %d times: %v", once.calls, err)
	}
	// One check at a time, and only of a Result of Index.
	var inner error
	busy := &onceStore{mapStore: s.store, id: one[0]}
	busy.f = func() (Type, bool, error) {
		refuse(t, "busy", ErrBusy, func() error {
			inner = check(ctx, res, s.store, s.refValues(), s.tips, ReachOptions{})
			return inner
		})
		return 0, false, errFault
	}
	refuse(t, "outer", errFault, func() error { return check(ctx, res, busy, one, s.tips, ReachOptions{}) })
	if inner == nil {
		t.Error("the reentrant call did not happen")
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("zero Result: panic: %v", p)
			}
		}()
		if err := check(ctx, &Result{}, s.store, nil, s.tips, ReachOptions{}); err == nil {
			t.Error("zero Result accepted")
		}
	}()
	if got, ok := ParseReachMode("7"); ok {
		t.Errorf(`"7": %+v`, got)
	}
}
