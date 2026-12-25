// SPDX-License-Identifier: BSD-3-Clause

package gitproto

import (
	"context"
	"math/rand/v2"
	"testing"
)

// foldPath drops exactly the code points HFS+ ignores: each end of each range
// is dropped, the code point just outside each end is kept.
func TestFoldPathIgnorableBoundaries(t *testing.T) {
	dropped := []rune{0x200c, 0x200d, 0x200f, 0x202a, 0x202c, 0x202e, 0x206a, 0x206f, 0xfeff}
	kept := []rune{0x200b, 0x2010, 0x2029, 0x202f, 0x2069, 0x2070, 0xfefe, 0xff00}
	for _, r := range dropped {
		if got := foldPath("a" + string(r) + "B"); got != "ab" {
			t.Errorf("foldPath with U+%04X = %q, want %q", r, got, "ab")
		}
	}
	for _, r := range kept {
		want := "a" + string(r) + "b"
		if got := foldPath("a" + string(r) + "B"); got != want {
			t.Errorf("foldPath with U+%04X = %q, want %q", r, got, want)
		}
	}
}

// The caller builds the path list from a map, so its order is random: the
// refusal must not depend on it. The pair named is the byte-wise smallest, and
// a path that is both a clash of names and of kinds reports the name clash.
func TestCheckPathClashesIsOrderIndependent(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{"case twins", []string{"x", "a", "A", "m/n", "b"},
			`gitproto: worktree: paths "A" and "a" are one name on a case-insensitive file system`},
		{"file and directory", []string{"x", "SUB", "sub/f", "y"},
			`gitproto: worktree: path "SUB" is a file or link, and a directory of "sub/f", on a case-insensitive file system`},
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for _, c := range cases {
		for i := 0; i < 200; i++ {
			ps := append([]string(nil), c.paths...)
			rng.Shuffle(len(ps), func(a, b int) { ps[a], ps[b] = ps[b], ps[a] })
			err := checkPathClashes(context.Background(), ps, WorktreeOptions{}.withDefaults())
			if err == nil || err.Error() != c.want {
				t.Fatalf("%s, order %q: error %v, want %q", c.name, ps, err, c.want)
			}
		}
	}
}
