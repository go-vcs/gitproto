package packfile

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// Four guards used to be held only by a test that never came back when they
// were removed (mutsweep: HUNG). Each is pinned here by a test that fails in a
// bounded time and says what the guard is for.

func TestGrowToKeepsRoomItHas(t *testing.T) {
	b := newBudget(Limits{MaxLiveBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxQuarantineBytes: 1 << 20})
	s := make([]int32, 3, 64)
	t2, err := growTo(b, s, 10)
	if err != nil || &t2[0] != &s[0] || b.live != 0 {
		t.Fatalf("room was enough: same array %v, live %d, err %v", &t2[0] == &s[0], b.live, err)
	}
	t3, err := growTo(b, s, 65)
	if err != nil || cap(t3) < 65 || b.live == 0 {
		t.Fatalf("room was not enough: cap %d, live %d, err %v", cap(t3), b.live, err)
	}
}

func TestGrowToFallsBackToTheExactSizeThenRefuses(t *testing.T) {
	// 100 elements of 4 bytes are wanted, the doubling (at least 16, here 200
	// elements, 800 bytes) does not fit in 500: the exact size does.
	b := newBudget(Limits{MaxLiveBytes: 500, MaxTotalBytes: 1 << 20, MaxQuarantineBytes: 1 << 20})
	s := make([]int32, 0, 100)
	got, err := growTo(b, s, 101)
	if err != nil || cap(got) != 101 {
		t.Fatalf("exact size fits and was refused or rounded up: cap %d, err %v", cap(got), err)
	}
	// Neither fits: a refusal, and nothing is allocated or charged.
	b = newBudget(Limits{MaxLiveBytes: 300, MaxTotalBytes: 1 << 20, MaxQuarantineBytes: 1 << 20})
	before := b.live
	got, err = growTo(b, s, 101)
	if !errors.Is(err, ErrLimit) || cap(got) != 100 || b.live != before {
		t.Fatalf("nothing fits: cap %d, live %d, err %v, want ErrLimit and the old slice", cap(got), b.live, err)
	}
}

func TestNTFSAnyComponentEndsOnAnyName(t *testing.T) {
	for _, name := range []string{"", "a", "abc", "a/b", "a\\b", "\\\\", "a\\b/c\\d"} {
		within(t, 5*time.Second, func() {
			if ntfsAnyComponent(name, func(string) bool { return false }) {
				t.Errorf("%q: a predicate that is never true was reported true", name)
			}
		})
	}
}

// withContext's release function must not wait for a wake-up that never ran:
// when ctx lives on, the source is left alone and the release returns.
func TestWithContextReleaseDoesNotWaitForAWakeThatNeverRan(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	_, release := withContext(context.Background(), c1)
	within(t, 5*time.Second, release)
}
