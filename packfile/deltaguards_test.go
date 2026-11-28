package packfile

import (
	"errors"
	"strings"
	"testing"
)

func TestDeltaGuards(t *testing.T) {
	base := []byte("0123456789")
	cases := []struct {
		name  string
		base  []byte
		delta []byte
		want  string // "" accepted
	}{
		{"empty to empty", nil, []byte{0, 0}, ""},
		{"header cut after the first byte", nil, []byte{0x80}, "header truncated"},
		{"header cut in the second varint", nil, []byte{0, 0x80}, "header truncated"},
		{"no header", nil, nil, "header truncated"},
		// 6-byte size varints are the longest accepted: bits 0..41.
		{"6-byte base size", base, []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x01, 0}, "base size"},
		{"7-byte base size", base, []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01, 0}, "too long"},
		{"copy offset byte missing", base, []byte{10, 1, 0x81}, "copy truncated"},
		{"copy size byte missing", base, []byte{10, 1, 0x90}, "copy truncated"},
		{"copy offset present, size missing", base, []byte{10, 1, 0x91, 0}, "copy truncated"},
		{"copy ok", base, []byte{10, 1, 0x91, 2, 1}, ""},
	}
	for _, c := range cases {
		_, err := ApplyDelta(c.base, c.delta, 1<<20)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
}
