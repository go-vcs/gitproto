// SPDX-License-Identifier: BSD-3-Clause

package index

import (
	"strings"
	"testing"
)

// parseNoPanic parses b and reports a panic as a failed assertion, so a
// refusal that goes missing shows up as "accepted or crashed", never as luck.
func parseNoPanic(t *testing.T, b []byte) (err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("Parse panicked instead of refusing: %v", r)
			err = nil
		}
	}()
	_, err = Parse(b, Limits{})
	return err
}

// cut keeps the first n bytes of a file as its body and seals it with a
// fresh trailer, so only the refusal under test can stop it.
func cut(b []byte, n int) []byte {
	return resum(append(append([]byte{}, b[:n]...), make([]byte, 20)...))
}

func TestParseRefusesTruncationsByName(t *testing.T) {
	one := []Entry{{Path: "a", Mode: 0o100644}}
	two := []Entry{{Path: "a", Mode: 0o100644}, {Path: "ab", Mode: 0o100644}}
	v4two := build(4, two)
	cases := []struct {
		name string
		b    []byte
		want string
	}{
		{"v4 prefix longer than the previous path", func() []byte {
			b := append([]byte{}, v4two...)
			b[12+62+3+62] = 0x7f
			return resum(b)
		}(), "prefix longer"},
		{"v4 entry ends before its prefix varint", cut(build(4, one), 12+62), "varint"},
		{"v4 varint cut in its continuation", func() []byte {
			b := cut(build(4, one), 12+62+1)
			b[12+62] = 0x80
			return resum(b)
		}(), "varint"},
		{"long v2 path without its NUL", cut(build(2, []Entry{{Path: strings.Repeat("a", 5000), Mode: 0o100644}}), 12+62+5000), "unterminated long path"},
		{"extension shorter than its head", build(2, one, []byte("TRE")), "truncated extension"},
		{"extension longer than the file", build(2, one, append(extension("TREE", nil)[:4], 0, 0, 1, 0)), "overruns"},
	}
	for _, c := range cases {
		err := parseNoPanic(t, c.b)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", c.name, err, c.want)
		}
	}
}

func TestVarintRefusalsDoNotPanic(t *testing.T) {
	long := make([]byte, 12)
	for i := range long {
		long[i] = 0xff
	}
	for name, b := range map[string][]byte{"empty": nil, "continuation cut": {0x80}, "ten bytes": long} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: panicked: %v", name, r)
				}
			}()
			if _, _, err := varint(b); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}()
	}
	// nine continuation bytes then an end is the longest accepted form
	nine := []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}
	if _, n, err := varint(nine); err != nil || n != 9 {
		t.Errorf("nine bytes: n=%d err=%v", n, err)
	}
	ten := append(append([]byte{}, nine[:8]...), 0x80, 0x00)
	if _, _, err := varint(ten); err == nil {
		t.Errorf("ten bytes: accepted")
	}
}
