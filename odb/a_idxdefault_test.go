package odb

import (
	"strconv"
	"testing"
)

// DefaultMaxIdxBytes is the bound withDefaults applies to an unset
// MaxIdxBytes, at either width of int, and it is never above the ceiling.
func TestDefaultMaxIdxBytesIsWhatTheStoreApplies(t *testing.T) {
	prev := intBits
	t.Cleanup(func() { intBits = prev })
	for _, bits := range []int{32, 64} {
		intBits = bits
		l, err := Limits{}.withDefaults()
		if err != nil {
			t.Fatalf("%d-bit defaults: %v", bits, err)
		}
		got := DefaultMaxIdxBytes()
		if got != l.MaxIdxBytes {
			t.Errorf("%d-bit: DefaultMaxIdxBytes = %d, the store applies %d", bits, got, l.MaxIdxBytes)
		}
		if got > maxIdxCeiling() {
			t.Errorf("%d-bit: default %d is above the ceiling %d", bits, got, maxIdxCeiling())
		}
	}
	intBits = strconv.IntSize
}
