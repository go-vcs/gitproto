package packfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// chargeSites runs one call and returns, for every distinct place that charged
// (the charge function and the three frames above it), the numbers of its first
// and last charge, and the total number of charges.
func chargeSites(t *testing.T, pack []byte, st Store, lim Limits) (sites map[[4]uintptr][2]int, total int) {
	t.Helper()
	sites = map[[4]uintptr][2]int{}
	hooks := &testHooks{budget: func(b *budget) {
		b.inject = func() bool {
			total++
			var pcs [4]uintptr
			runtime.Callers(2, pcs[:])
			s, seen := sites[pcs]
			if !seen {
				s[0] = total
			}
			s[1] = total
			sites[pcs] = s
			return false
		}
	}}
	if res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, lim, hooks); err != nil || res == nil {
		t.Fatalf("the accepted call: %v", err)
	}
	return sites, total
}

// callerIsGrowTo reports whether the charge being injected was made by growTo.
func callerIsGrowTo() bool {
	pcs := make([]uintptr, 8)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "growTo") {
			return true
		}
		if !more {
			return false
		}
	}
}

// failFrom runs the call with every charge from the k-th on refused, as the
// limit would once reached.
func failFrom(t *testing.T, pack []byte, st Store, lim Limits, k int) (*Result, error) {
	t.Helper()
	calls := 0
	hooks := &testHooks{budget: func(b *budget) {
		b.inject = func() bool { calls++; return calls >= k }
	}}
	return indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), st, lim, hooks)
}

// Every place that charges the budget must turn a refusal into an error and
// never into a partial result: the refusal of each charge point, first and last
// use, is injected in turn, and the call must return ErrLimit and no Result.
func TestEveryChargeRefusalIsAnError(t *testing.T) {
	type scenario struct {
		name string
		pack []byte
		st   Store
		lim  Limits
	}
	var all []scenario
	for _, s := range detShapesSized(true) {
		all = append(all, scenario{s.name, s.pack, s.st, Limits{}})
	}
	tp, tst, _ := thinRepoPack(3)
	all = append(all, scenario{"thin pushes into a non-empty repository", tp, tst, Limits{}})
	{
		// 16 entries fill the table: appending the thin base grows it.
		var p packBuilder
		fst := mapStore{}
		for i := 0; i < 15; i++ {
			p.blob(pattern(200, i))
		}
		p.thin(fst, pattern(3000, 99), []byte("x"))
		all = append(all, scenario{"thin base appended to a full table", fastPack(p.objs), fst, Limits{}})
	}
	// A delta chain deeper than the resolver's first frame table: the table
	// of frames grows while resolving.
	all = append(all, scenario{"delta chain of 40", deltaChainPack(40), nil, Limits{}})
	{
		// Names that make git's verify_ordered keep duplicate candidates
		// ("a00" then "a00.x", 40 times): the candidates' stack grows.
		var tr []byte
		var id [20]byte
		for i := 0; i < 40; i++ {
			for _, n := range []string{fmt.Sprintf("a%02d", i), fmt.Sprintf("a%02d.x", i)} {
				tr = append(tr, "100644 "...)
				tr = append(tr, n...)
				tr = append(tr, 0)
				tr = append(tr, id[:]...)
			}
		}
		all = append(all, scenario{"tree that stacks duplicate candidates", fastPack([]pobj{{typ: 2, data: tr}}), nil, Limits{}})
	}
	for _, r := range detReprosSized(true) {
		// The accepted twin: the same pack, with the limits that refused it lifted.
		lim := r.lim
		lim.MaxLiveBytes, lim.MaxTotalBytes = 0, 0
		all = append(all, scenario{r.name + " (accepted twin)", r.pack, r.st, lim})
	}
	// The scenarios share nothing (each call has its own hooks and directory,
	// no global is written) and nothing here measures the heap, so they run in
	// parallel with each other. They are parallel SUBtests: they all finish
	// before this test returns, hence before the next top-level test (the
	// detector, which reads the heap) starts, so they cannot disturb its readings.
	for _, s := range all {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			everyChargeRefusal(t, s.name, s.pack, s.st, s.lim)
		})
	}
}

func everyChargeRefusal(t *testing.T, name string, pack []byte, st Store, lim Limits) {
	type scenario struct {
		name string
		pack []byte
		st   Store
		lim  Limits
	}
	for _, s := range []scenario{{name, pack, st, lim}} {
		// The refusal is injected, not earned: the limits are out of the way.
		s.lim = detGenLimits(s.lim)
		sites, total := chargeSites(t, s.pack, s.st, s.lim)
		ks := map[int]bool{1: true, total: true}
		for _, n := range sites {
			ks[n[0]], ks[n[1]] = true, true
		}
		for k := range ks {
			// A single refusal: a caller that drops the error would go on
			// and succeed, which a refusal of every later charge hides.
			// growTo tries the doubled size and then the exact one, so a
			// refusal of its first try is retried by design: both are refused.
			calls, inGrow := 0, false
			one := &testHooks{budget: func(b *budget) {
				b.inject = func() bool {
					calls++
					if calls == k {
						inGrow = callerIsGrowTo()
						return true
					}
					return inGrow && calls == k+1
				}
			}}
			if res, err := indexWith(context.Background(), bytes.NewReader(s.pack), t.TempDir(), s.st, s.lim, one); !errors.Is(err, ErrLimit) || res != nil {
				t.Errorf("%s: only charge %d of %d refused, the call returned %v (result %v)", s.name, k, total, err, res != nil)
			}
			res, err := failFrom(t, s.pack, s.st, s.lim, k)
			if !errors.Is(err, ErrLimit) {
				t.Errorf("%s: charge %d of %d refused, the call returned %v", s.name, k, total, err)
			}
			if res != nil {
				t.Errorf("%s: charge %d refused, and a Result came back", s.name, k)
			}
		}
		t.Logf("%s: %d charges, %d distinct sites, %d refusals injected", s.name, total, len(sites), len(ks))
	}
}

// A detector scenario that is refused measures nothing of the path after the
// refusal: every reproduction has an accepted twin, which is held to the same
// bounds as the shapes, with the limits set to what the twin charged.
func TestDetectorReproductionTwinsAreAccepted(t *testing.T) {
	for _, r := range detRepros() {
		twin := r.lim
		gen := detRun(t, r.pack, r.st, detGenLimits(twin), false)
		if gen.err != nil {
			t.Fatalf("%s: the twin is refused: %v", r.name, gen.err)
		}
		lim := twin
		lim.MaxLiveBytes, lim.MaxTotalBytes = gen.b.peakLive, gen.b.inflated
		m := detRun(t, r.pack, r.st, lim, true)
		if m.err != nil {
			t.Fatalf("%s: limits equal to what the twin charged refuse it: %v", r.name, m.err)
		}
		detCheck(t, r.name+" (twin)", m, lim)
		t.Logf("%s: twin charged live %d inflated %d, held %d, counted %d", r.name, gen.b.peakLive, gen.b.inflated, m.heap, m.counted)
	}
}
