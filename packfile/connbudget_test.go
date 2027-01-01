package packfile

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"
)

// chainPack is n commits in a chain, each with its own tree and blob: 3n
// objects, every one reached from the last commit.
func chainPack(n int) ([]byte, ID) {
	var objs []pobj
	var prev []ID
	var tip ID
	for i := 0; i < n; i++ {
		blob := []byte(fmt.Sprintf("blob %d", i))
		tree := tent("100644", "f", blobID(blob))
		commit := commitOf(hashObject(Tree, tree), prev...)
		objs = append(objs, pobj{typ: 3, data: blob}, pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit})
		tip = hashObject(Commit, commit)
		prev = []ID{tip}
	}
	return buildPack(objs...), tip
}

// chainPackStored is chainPack without its blobs, which the returned store holds
// instead: CheckConnectivity asks the store for each of them, and charges the
// answers.
func chainPackStored(n int) ([]byte, mapStore, ID) {
	st := mapStore{}
	var objs []pobj
	var prev []ID
	var tip ID
	for i := 0; i < n; i++ {
		blob := []byte(fmt.Sprintf("blob %d", i))
		st.add(Blob, blob)
		tree := tent("100644", "f", blobID(blob))
		commit := commitOf(hashObject(Tree, tree), prev...)
		objs = append(objs, pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit})
		tip = hashObject(Commit, commit)
		prev = []ID{tip}
	}
	return buildPack(objs...), st, tip
}

// connCharges runs both checks on res, which must ACCEPT, and returns what each
// charged.
func connCharges(t *testing.T, res *Result, st Store, tips []Tip) (referenced, connectivity int64) {
	t.Helper()
	// The checks charge the push's own budget (res.ix.b): the charge is what
	// the watch seam sees, and it is given back when the check returns.
	b := res.ix.b
	var charge int64
	b.watch = func(_, n int64) { charge += n }
	defer func() { b.watch = nil }()
	live := b.live
	if err := CheckReferenced(context.Background(), res, tips); err != nil {
		t.Fatalf("CheckReferenced refused an accepted push: %v", err)
	}
	referenced = charge
	// CheckConnectivity charges each store answer as it keeps it: the sum.
	charge = 0
	if err := CheckConnectivity(context.Background(), res, st, tips); err != nil {
		t.Fatalf("CheckConnectivity refused an accepted push: %v", err)
	}
	if b.live != live {
		t.Fatalf("live bytes %d before the checks, %d after: the tables were not given back", live, b.live)
	}
	return referenced, charge
}

// The charge follows the pack: twice the objects, twice the charge, and it is
// never below what the check really allocated.
func TestConnectivityChargeIsProportionalAndCoversTheAllocation(t *testing.T) {
	var charged [2]int64
	for i, n := range []int{500, 1000} {
		pack, tip := chainPack(n)
		res := mustIndex(t, pack, nil, Limits{})
		tips := []Tip{{ID: tip, Want: Commit}}
		charged[i], _ = connCharges(t, res, nil, tips)

		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		if err := CheckReferenced(context.Background(), res, tips); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		if alloc := int64(after.TotalAlloc - before.TotalAlloc); alloc > charged[i] {
			t.Errorf("%d commits: allocated %d bytes, charged %d", n, alloc, charged[i])
		}
	}
	if r := float64(charged[1]) / float64(charged[0]); r < 1.8 || r > 2.2 {
		t.Errorf("charged %d for 500 commits and %d for 1000: ratio %.2f, want about 2", charged[0], charged[1], r)
	}
}

// A budget refusal is an error naming the limit and nothing is answered: exactly
// at the charge the check passes, one byte under it, it is refused.
func TestConnectivityRefusesWhenItsTablesDoNotFit(t *testing.T) {
	pack, st, tip := chainPackStored(300)
	res := mustIndex(t, pack, nil, Limits{})
	tips := []Tip{{ID: tip, Want: Commit}}
	ref, conn := connCharges(t, res, st, tips)
	if ref == 0 || conn == 0 {
		t.Fatalf("charges %d and %d: nothing is charged", ref, conn)
	}
	ctx := context.Background()
	check := map[string]struct {
		charge int64
		run    func() error
	}{
		"referenced":   {ref, func() error { return CheckReferenced(ctx, res, tips) }},
		"connectivity": {conn, func() error { return CheckConnectivity(ctx, res, st, tips) }},
	}
	// The limit is the push's: what Index still holds counts, so the checks fit
	// at exactly live + charge (round 3, C1: each check had a fresh budget and
	// could hold a full MaxLiveBytes on top of the push's).
	b := res.ix.b
	held := b.live
	if held == 0 {
		t.Fatal("Index left nothing charged: the Result's tables are not accounted")
	}
	for name, c := range check {
		b.maxLive = held + c.charge
		if err := c.run(); err != nil {
			t.Errorf("%s at its charge: %v", name, err)
		}
		b.maxLive = held + c.charge - 1
		if err := c.run(); !errors.Is(err, ErrLimit) {
			t.Errorf("%s one byte under its charge: %v", name, err)
		}
	}
}

// Round 3, C2: the checks run under the push's deadline (Limits.Timeout counted
// from Index's start), whatever context they are given.
//
// The test does not race the wall clock: a 100 ms Timeout was exceeded by the
// first check alone under -race on a loaded runner. It indexes with a Timeout
// no run reaches, pins that the stored deadline is counted from Index's start,
// then moves that deadline into the past.
func TestConnectivityChecksApplyTheTimeout(t *testing.T) {
	const timeout = time.Hour
	pack, tip := chainPack(5)
	before := time.Now()
	res := mustIndex(t, pack, nil, Limits{Timeout: timeout})
	after := time.Now()
	if d := res.ix.deadline; d.Before(before.Add(timeout)) || d.After(after.Add(timeout)) {
		t.Fatalf("deadline %v, want within [%v, %v] (Timeout counted from Index's start)",
			d, before.Add(timeout), after.Add(timeout))
	}
	tips := []Tip{{ID: tip, Want: Commit}}
	ctx := context.Background()
	if err := CheckReferenced(ctx, res, tips); err != nil {
		t.Fatalf("inside the Timeout: %v", err)
	}
	res.ix.deadline = time.Now().Add(-time.Second)
	if err := CheckReferenced(ctx, res, tips); !errors.Is(err, ErrLimit) {
		t.Errorf("CheckReferenced after the push's Timeout: %v, want ErrLimit", err)
	}
	if err := CheckConnectivity(ctx, res, nil, tips); !errors.Is(err, ErrLimit) {
		t.Errorf("CheckConnectivity after the push's Timeout: %v, want ErrLimit", err)
	}
}

// busyStore calls the check back from inside a store lookup.
type busyStore struct {
	mapStore
	res  *Result
	tips []Tip
	err  error
}

func (s *busyStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	s.err = CheckReferenced(ctx, s.res, s.tips)
	return s.mapStore.Type(ctx, id)
}

// connBusyStore calls CheckConnectivity back from inside a store lookup.
type connBusyStore struct {
	mapStore
	res  *Result
	tips []Tip
	err  error
}

func (s *connBusyStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	s.err = CheckConnectivity(ctx, s.res, nil, s.tips)
	return s.mapStore.Type(ctx, id)
}

// CheckConnectivity itself refuses to start while the Result is in use, and a
// Result that Index did not make.
func TestCheckConnectivityRefusesABusyOrForeignResult(t *testing.T) {
	pack, tip := chainPack(3)
	res := mustIndex(t, pack, nil, Limits{})
	st := &connBusyStore{mapStore: mapStore{}, res: res, tips: []Tip{{ID: tip, Want: Commit}}}
	_ = CheckConnectivity(context.Background(), res, st, []Tip{{ID: ID{1}}})
	if !errors.Is(st.err, ErrBusy) {
		t.Fatalf("CheckConnectivity inside a check: %v, want ErrBusy", st.err)
	}
	if err := CheckConnectivity(context.Background(), &Result{}, nil, nil); err == nil {
		t.Fatal("CheckConnectivity on a Result Index did not make: nil error")
	}
}

// Round 3, C1: the checks share the Result's account, so two at the same time
// are refused rather than allowed to charge it unsynchronised.
func TestConnectivityChecksAreOneAtATime(t *testing.T) {
	pack, tip := chainPack(3)
	res := mustIndex(t, pack, nil, Limits{})
	st := &busyStore{mapStore: mapStore{}, res: res, tips: []Tip{{ID: tip, Want: Commit}}}
	// A tip that is not in the pack makes the check ask the store.
	_ = CheckConnectivity(context.Background(), res, st, []Tip{{ID: ID{1}}})
	if !errors.Is(st.err, ErrBusy) {
		t.Fatalf("a check started inside a check: %v, want ErrBusy", st.err)
	}
	if err := CheckReferenced(context.Background(), res, st.tips); err != nil {
		t.Fatalf("the Result is not released after a check: %v", err)
	}
}

// Every charge point in turn refused: each refusal is an error.
func TestConnectivityEveryChargeRefusalIsAnError(t *testing.T) {
	pack, st, tip := chainPackStored(20)
	res := mustIndex(t, pack, nil, Limits{})
	tips := []Tip{{ID: tip, Want: Commit}}
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"referenced":   func() error { return CheckReferenced(ctx, res, tips) },
		"connectivity": func() error { return CheckConnectivity(ctx, res, st, tips) },
	} {
		calls := 0
		res.ix.b.inject = func() bool { calls++; return true }
		err := run()
		res.ix.b.inject = nil
		if !errors.Is(err, ErrLimit) || calls == 0 {
			t.Errorf("%s with every charge refused: err %v after %d charges", name, err, calls)
		}
	}
}

// A thin push into a repository that already holds objects: accepted by both
// checks, the appended base is excepted and the closure is found in the store.
func TestConnectivityOfAThinPushIntoANonEmptyRepository(t *testing.T) {
	st := mapStore{}
	for i := 0; i < 50; i++ {
		st.add(Blob, []byte(fmt.Sprintf("held %d", i)))
	}
	base := []byte("the base held by the repository")
	baseID := st.add(Blob, base)
	changed := append([]byte("changed: "), base...)
	tree := tent("100644", "f", blobID(changed))
	treeID := hashObject(Tree, tree)
	commit := commitOf(treeID)
	pack := buildPack(
		pobj{typ: typeRefDelta, ref: baseID, data: insertDelta(len(base), changed)},
		pobj{typ: 2, data: tree},
		pobj{typ: 1, data: commit},
	)
	res := mustIndex(t, pack, st, Limits{})
	if len(res.Bases) != 1 || res.Bases[0] != baseID {
		t.Fatalf("bases %v, want [%s]", res.Bases, baseID)
	}
	tips := []Tip{{ID: hashObject(Commit, commit), Want: Commit}}
	ref, conn := connCharges(t, res, st, tips)
	// The pack and the appended base answer every link: only CheckReferenced's
	// tables are charged, CheckConnectivity has no store answer to keep.
	if ref == 0 || conn != 0 {
		t.Errorf("charges %d and %d", ref, conn)
	}
	// The same push refused under a budget one byte short of its charge.
	res.ix.b.maxLive = res.ix.b.live + ref - 1
	if err := CheckReferenced(context.Background(), res, tips); !errors.Is(err, ErrLimit) {
		t.Errorf("thin push, budget short: %v", err)
	}
}

// Each place the checks ask whether the context is alive is honoured: the
// answer is "cancelled" at one of them in turn, and the check says so.
func TestConnectivityEveryContextCheckIsHonoured(t *testing.T) {
	pack, tip := chainPack(5)
	res := mustIndex(t, pack, nil, Limits{})
	tips := []Tip{{ID: tip, Want: Commit}}
	ctx := context.Background()
	runs := map[string]func() error{
		"referenced":   func() error { return CheckReferenced(ctx, res, tips) },
		"connectivity": func() error { return CheckConnectivity(ctx, res, nil, tips) },
	}
	for name, run := range runs {
		count := &flakyCtx{Context: ctx}
		res.ix.hooks = &testHooks{alive: func() error { count.calls++; return nil }}
		if err := run(); err != nil {
			t.Fatalf("%s: the accepted push: %v", name, err)
		}
		if count.calls < 2 {
			t.Fatalf("%s: only %d context checks", name, count.calls)
		}
		for k := 1; k <= count.calls; k++ {
			c := &flakyCtx{Context: ctx, k: k}
			res.ix.hooks = &testHooks{alive: c.Err}
			if err := run(); !errors.Is(err, context.Canceled) {
				t.Errorf("%s: cancelled at check %d of %d: %v", name, k, count.calls, err)
			}
		}
	}
}
