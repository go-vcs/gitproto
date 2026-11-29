package packfile

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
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

// connCharges runs both checks on res, which must ACCEPT, and returns what each
// charged.
func connCharges(t *testing.T, res *Result, st Store, tips []Tip) (referenced, connectivity int64) {
	t.Helper()
	var got []*budget
	res.hooks = &testHooks{budget: func(b *budget) { got = append(got, b) }}
	if err := CheckReferenced(context.Background(), res, tips); err != nil {
		t.Fatalf("CheckReferenced refused an accepted push: %v", err)
	}
	if err := CheckConnectivity(context.Background(), res, st, tips); err != nil {
		t.Fatalf("CheckConnectivity refused an accepted push: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("%d budgets made, want 2", len(got))
	}
	return got[0].live, got[1].live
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
	pack, tip := chainPack(300)
	res := mustIndex(t, pack, nil, Limits{})
	tips := []Tip{{ID: tip, Want: Commit}}
	ref, conn := connCharges(t, res, nil, tips)
	if ref == 0 || conn == 0 {
		t.Fatalf("charges %d and %d: nothing is charged", ref, conn)
	}
	ctx := context.Background()
	check := map[string]struct {
		charge int64
		run    func() error
	}{
		"referenced":   {ref, func() error { return CheckReferenced(ctx, res, tips) }},
		"connectivity": {conn, func() error { return CheckConnectivity(ctx, res, nil, tips) }},
	}
	for name, c := range check {
		res.lim = Limits{MaxLiveBytes: c.charge}
		if err := c.run(); err != nil {
			t.Errorf("%s at its charge: %v", name, err)
		}
		res.lim = Limits{MaxLiveBytes: c.charge - 1}
		if err := c.run(); !errors.Is(err, ErrLimit) {
			t.Errorf("%s one byte under its charge: %v", name, err)
		}
	}
}

// Every charge point in turn refused: each refusal is an error.
func TestConnectivityEveryChargeRefusalIsAnError(t *testing.T) {
	pack, tip := chainPack(20)
	res := mustIndex(t, pack, nil, Limits{})
	tips := []Tip{{ID: tip, Want: Commit}}
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"referenced":   func() error { return CheckReferenced(ctx, res, tips) },
		"connectivity": func() error { return CheckConnectivity(ctx, res, nil, tips) },
	} {
		calls := 0
		res.hooks = &testHooks{budget: func(b *budget) { b.inject = func() bool { calls++; return true } }}
		if err := run(); !errors.Is(err, ErrLimit) || calls == 0 {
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
	if ref == 0 || conn == 0 {
		t.Errorf("charges %d and %d", ref, conn)
	}
	// The same push refused under a budget one byte short of its charge.
	res.lim = Limits{MaxLiveBytes: ref - 1}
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
		res.hooks = &testHooks{alive: func() error { count.calls++; return nil }}
		if err := run(); err != nil {
			t.Fatalf("%s: the accepted push: %v", name, err)
		}
		if count.calls < 2 {
			t.Fatalf("%s: only %d context checks", name, count.calls)
		}
		for k := 1; k <= count.calls; k++ {
			c := &flakyCtx{Context: ctx, k: k}
			res.hooks = &testHooks{alive: c.Err}
			if err := run(); !errors.Is(err, context.Canceled) {
				t.Errorf("%s: cancelled at check %d of %d: %v", name, k, count.calls, err)
			}
		}
	}
}
