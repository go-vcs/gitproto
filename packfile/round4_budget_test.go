package packfile

import (
	"context"
	"errors"
	"math"
	"testing"
)

// The guards of the budget that grows with the bytes received: each one is
// pinned by a value, so that deleting it changes an answer.

func TestSatAddSaturates(t *testing.T) {
	for _, c := range []struct{ a, b, want int64 }{
		{1, 2, 3},
		{math.MaxInt64, 1, math.MaxInt64},
		{math.MaxInt64 - 1, 2, math.MaxInt64},
		{math.MaxInt64 - 1, 1, math.MaxInt64},
		{0, math.MaxInt64, math.MaxInt64},
	} {
		if got := satAdd(c.a, c.b); got != c.want {
			t.Errorf("satAdd(%d, %d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestAutoLimitsGrowWithWhatWasReceived(t *testing.T) {
	const big = int64(1) << 50
	var recv int64
	mk := func(auto uint8) *budget {
		return &budget{maxLive: big, maxInfl: big, maxDisk: big, auto: auto, recv: &recv}
	}
	for _, r := range []int64{0, 1 << 20, 5 << 20} {
		recv = r
		if got, want := mk(autoLive).liveLimit(), autoFloor+autoLiveK*r; got != want {
			t.Errorf("live limit at %d received: %d, want %d", r, got, want)
		}
		if got, want := mk(autoTotal).inflLimit(), autoFloor+autoTotalK*r; got != want {
			t.Errorf("total limit at %d received: %d, want %d", r, got, want)
		}
		if got, want := mk(autoDisk).diskLimit(), autoFloor+(1+autoDiskK)*r; got != want {
			t.Errorf("disk limit at %d received: %d, want %d", r, got, want)
		}
	}
	// A limit that is not automatic is exact, whatever was received.
	recv = 1 << 20
	b := &budget{maxLive: 7, maxInfl: 8, maxDisk: 9, recv: &recv}
	if b.liveLimit() != 7 || b.inflLimit() != 8 || b.diskLimit() != 9 {
		t.Errorf("fixed limits moved: %d %d %d", b.liveLimit(), b.inflLimit(), b.diskLimit())
	}
	// An automatic limit never exceeds its ceiling.
	b = &budget{maxLive: 100, maxInfl: 100, maxDisk: 100, auto: autoLive | autoTotal | autoDisk, recv: &recv}
	if b.liveLimit() != 100 || b.inflLimit() != 100 || b.diskLimit() != 100 {
		t.Errorf("ceilings not applied: %d %d %d", b.liveLimit(), b.inflLimit(), b.diskLimit())
	}
}

// A store that does not hold an object is a missing base, never a limit, even
// when the budget has less room left than MaxObjectBytes.
func TestReadStoreMissingObjectIsNotALimit(t *testing.T) {
	var recv int64
	lim := Limits{MaxObjectBytes: 1 << 20}
	ix := &indexer{
		ctx: context.Background(),
		st:  mapStore{},
		lim: lim,
		b:   &budget{maxLive: 100, maxInfl: 100, maxDisk: 100, recv: &recv},
	}
	_, _, err := ix.readStore(ID{1})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing object: %v, want ErrNotFound", err)
	}
	if errors.Is(err, ErrLimit) {
		t.Fatalf("missing object reported as a limit: %v", err)
	}
}

func TestAutoChargesRefuseAtTheGrownLimit(t *testing.T) {
	const big = int64(1) << 50
	var recv int64
	b := &budget{maxLive: big, maxInfl: big, maxDisk: big, auto: autoLive | autoTotal | autoDisk, recv: &recv}
	if err := b.chargeDisk(autoFloor); err != nil {
		t.Fatalf("exactly the floor: %v", err)
	}
	if err := b.chargeDisk(1); err == nil {
		t.Error("one byte past the floor on disk is accepted")
	}
	if err := b.chargeLive(autoFloor); err != nil {
		t.Fatalf("exactly the floor: %v", err)
	}
	if err := b.chargeLive(1); err == nil {
		t.Error("one byte past the floor held is accepted")
	}
	if err := b.chargeInflated(autoFloor); err != nil {
		t.Fatalf("exactly the floor: %v", err)
	}
	if err := b.chargeInflated(1); err == nil {
		t.Error("one byte past the floor inflated is accepted")
	}
	recv = 1 << 20 // more received: more allowed
	if err := b.chargeDisk(1); err != nil {
		t.Errorf("the limit did not grow on disk: %v", err)
	}
	if err := b.chargeLive(1); err != nil {
		t.Errorf("the limit did not grow live: %v", err)
	}
	if err := b.chargeInflated(1); err != nil {
		t.Errorf("the limit did not grow inflated: %v", err)
	}
}
