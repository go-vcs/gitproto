package repo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// hostileLevels builds n nested directories, each holding a shaped `.git`
// whose config (one shared ~1 MiB file, hard-linked) parses and then makes the
// candidate be rejected (core.worktree names a missing directory), so the walk
// would climb past every level. It returns the deepest directory.
func hostileLevels(t *testing.T, n int) string {
	t.Helper()
	w := real(t, t.TempDir())
	cfg := filepath.Join(w, "big.config")
	pad := "# " + strings.Repeat("x", 62) + "\n"
	body := "[core]\n\tworktree = /nonexistent-discover-budget\n" +
		strings.Repeat(pad, (1<<20-100)/len(pad))
	write(t, cfg, body)
	d := w
	for i := 0; i < n; i++ {
		d = mkdir(t, filepath.Join(d, "l"))
		g := filepath.Join(d, ".git")
		handGitDir(t, g, false)
		if err := os.Link(cfg, filepath.Join(g, "config")); err != nil {
			t.Skip("hard links unavailable: ", err)
		}
	}
	return d
}

// F2: a rejected candidate costs its config read, and one Discover may read
// only Limits.MaxDiscoverConfigBytes of config in all.
func TestDiscoverConfigBudget(t *testing.T) {
	const levels = 150
	deep := hostileLevels(t, levels)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	t0 := time.Now()
	_, err := Discover(deep, Options{})
	el := time.Since(t0)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("150 hostile levels: %v", err)
	}
	// 8 MiB of config at ~1 MiB per level: allocations stay a small multiple
	// of the budget (unbounded would be 150 levels, ~19x more).
	if got := after.TotalAlloc - before.TotalAlloc; got > 160<<20 {
		t.Fatalf("allocated %d MiB", got>>20)
	}
	if el > 5*time.Second {
		t.Fatalf("took %v", el)
	}

	// A small budget refuses sooner; a raised one lets the walk finish.
	small := Options{Limits: Limits{MaxDiscoverConfigBytes: 1 << 20}}
	if _, err := Discover(deep, small); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("1 MiB budget: %v", err)
	}
	few := hostileLevels(t, 3)
	if _, err := Discover(few, Options{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("3 levels: %v", err)
	}
}

// The budget is per Discover: a second call starts afresh, and Open has none.
func TestDiscoverConfigBudgetIsPerCall(t *testing.T) {
	few := hostileLevels(t, 6)
	for i := 0; i < 3; i++ {
		if _, err := Discover(few, Options{Limits: Limits{MaxDiscoverConfigBytes: 7 << 20}}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	// Exactly at the bound passes; one byte under fails.
	st, err := os.Stat(filepath.Join(few, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(few, Options{Limits: Limits{MaxDiscoverConfigBytes: 6 * (st.Size() + candidateCost)}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exact budget: %v", err)
	}
	if _, err := Discover(few, Options{Limits: Limits{MaxDiscoverConfigBytes: 6*(st.Size()+candidateCost) - 1}}); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("one byte short: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := Open(filepath.Join(few, ".git"), Options{Limits: Limits{MaxDiscoverConfigBytes: 1}}); errors.Is(err, packfile.ErrLimit) {
			t.Fatal("Open is not budgeted")
		}
	}
}

// R1: rejected shaped candidates with TINY configs cost a fixed amount of the
// budget each, so 450 of them end in ErrLimit after at most 128 candidates,
// with and without NoHops, instead of walking all 450 levels.
func TestDiscoverCandidateCost(t *testing.T) {
	if candidateCost*128 != defaultMaxDiscoverConfigBytes {
		t.Fatalf("candidateCost %d does not divide the default budget into 128", candidateCost)
	}
	const levels = 450
	w := real(t, t.TempDir())
	d := w
	for i := 0; i < levels; i++ {
		d = mkdir(t, filepath.Join(d, "l"))
		g := filepath.Join(d, ".git")
		handGitDir(t, g, false)
		write(t, filepath.Join(g, "config"), "[core]\n\tworktree = /nonexistent-discover-cost\n")
	}
	for _, nh := range []bool{false, true} {
		_, err := Discover(d, Options{NoHops: nh})
		if !errors.Is(err, packfile.ErrLimit) {
			t.Fatalf("NoHops=%v: %v", nh, err)
		}
	}
	// Deterministic bound (no timing): exactly one fixed cost per candidate.
	per := int64(candidateCost + len("[core]\n\tworktree = /nonexistent-discover-cost\n"))
	if _, err := Discover(d, Options{Limits: Limits{MaxDiscoverConfigBytes: levels * per}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exact budget: %v", err)
	}
	if _, err := Discover(d, Options{Limits: Limits{MaxDiscoverConfigBytes: levels*per - 1}}); !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("one byte short: %v", err)
	}
}

// R1 (round 3): candidates rejected BEFORE the config read are charged too.
func TestDiscoverCandidateCostRejectedEarly(t *testing.T) {
	// 450 levels overflow PATH_MAX once `.git/objects` is appended; 300 is
	// well past the 128 candidates the default budget allows.
	const levels = 300
	for _, row := range []struct {
		name  string
		setup func(t *testing.T, g string)
		nh    []bool
	}{
		{"commondir to a non-git directory", func(t *testing.T, g string) {
			write(t, filepath.Join(g, "commondir"), "../nowhere\n")
		}, []bool{false}},
		{"garbage HEAD", func(t *testing.T, g string) {
			write(t, filepath.Join(g, "HEAD"), "garbage\n")
		}, []bool{false, true}},
	} {
		t.Run(row.name, func(t *testing.T) {
			d := real(t, t.TempDir())
			for i := 0; i < levels; i++ {
				d = mkdir(t, filepath.Join(d, "l"))
				g := filepath.Join(d, ".git")
				handGitDir(t, g, false)
				row.setup(t, g)
			}
			for _, nh := range row.nh {
				_, err := Discover(d, Options{NoHops: nh})
				if !errors.Is(err, packfile.ErrLimit) {
					t.Fatalf("NoHops=%v: %v", nh, err)
				}
				// Exact: one candidate cost each, nothing else.
				if _, err := Discover(d, Options{NoHops: nh, Limits: Limits{MaxDiscoverConfigBytes: levels * candidateCost}}); errors.Is(err, packfile.ErrLimit) {
					t.Fatalf("NoHops=%v exact budget: %v", nh, err)
				}
				if _, err := Discover(d, Options{NoHops: nh, Limits: Limits{MaxDiscoverConfigBytes: levels*candidateCost - 1}}); !errors.Is(err, packfile.ErrLimit) {
					t.Fatalf("NoHops=%v one byte short: %v", nh, err)
				}
			}
		})
	}
}
