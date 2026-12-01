package packfile

import (
	"math"
	"testing"
)

// The default budgets follow MaxPackBytes: a deployment that accepts a larger
// pack must not be refused by a fixed constant.
func TestDefaultBudgetsFollowTheInput(t *testing.T) {
	d := Limits{}.withDefaults()
	if d.MaxTotalBytes != DefaultLimits.MaxTotalBytes || d.MaxLiveBytes != DefaultLimits.MaxLiveBytes {
		t.Fatalf("the defaults changed: %d %d, DefaultLimits %d %d", d.MaxTotalBytes, d.MaxLiveBytes, DefaultLimits.MaxTotalBytes, DefaultLimits.MaxLiveBytes)
	}
	for _, pack := range []int64{300 << 20, 1 << 30, 8 << 30, 64 << 30} {
		l := Limits{MaxPackBytes: pack}.withDefaults()
		if want := max(int64(minTotalBytes), 2*pack); l.MaxTotalBytes != want {
			t.Errorf("MaxPackBytes %d: MaxTotalBytes %d, want %d", pack, l.MaxTotalBytes, want)
		}
		if want := max(int64(minLiveBytes), pack/4); l.MaxLiveBytes != want {
			t.Errorf("MaxPackBytes %d: MaxLiveBytes %d, want %d", pack, l.MaxLiveBytes, want)
		}
	}
	small := Limits{MaxPackBytes: 1 << 20}.withDefaults()
	if small.MaxTotalBytes != minTotalBytes || small.MaxLiveBytes != minLiveBytes {
		t.Errorf("a small pack gets %d and %d, the floors are %d and %d", small.MaxTotalBytes, small.MaxLiveBytes, minTotalBytes, minLiveBytes)
	}
	// An explicit value is kept; a huge MaxPackBytes saturates instead of wrapping.
	e := Limits{MaxPackBytes: 8 << 30, MaxTotalBytes: 123, MaxLiveBytes: 456}.withDefaults()
	if e.MaxTotalBytes != 123 || e.MaxLiveBytes != 456 {
		t.Errorf("explicit limits replaced: %d %d", e.MaxTotalBytes, e.MaxLiveBytes)
	}
	if h := (Limits{MaxPackBytes: math.MaxInt64}).withDefaults(); h.MaxTotalBytes != math.MaxInt64 || h.MaxLiveBytes != math.MaxInt64/4 {
		t.Errorf("MaxInt64 pack: %d %d", h.MaxTotalBytes, h.MaxLiveBytes)
	}
}
