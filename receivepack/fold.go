package receivepack

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// defaultIgnorable lists the Default_Ignorable_Code_Point ranges of Unicode
// (DerivedCoreProperties.txt): code points a name keeps and a file system
// (HFS+ ignores the ones git lists in is_hfs_dotgit, and renderers show none of
// them) does not tell apart.
var defaultIgnorable = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x00ad, Hi: 0x00ad, Stride: 1},
		{Lo: 0x034f, Hi: 0x034f, Stride: 1},
		{Lo: 0x061c, Hi: 0x061c, Stride: 1},
		{Lo: 0x115f, Hi: 0x1160, Stride: 1},
		{Lo: 0x17b4, Hi: 0x17b5, Stride: 1},
		{Lo: 0x180b, Hi: 0x180f, Stride: 1},
		{Lo: 0x200b, Hi: 0x200f, Stride: 1},
		{Lo: 0x202a, Hi: 0x202e, Stride: 1},
		{Lo: 0x2060, Hi: 0x206f, Stride: 1},
		{Lo: 0x3164, Hi: 0x3164, Stride: 1},
		{Lo: 0xfe00, Hi: 0xfe0f, Stride: 1},
		{Lo: 0xfeff, Hi: 0xfeff, Stride: 1},
		{Lo: 0xffa0, Hi: 0xffa0, Stride: 1},
		{Lo: 0xfff0, Hi: 0xfff8, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x1bca0, Hi: 0x1bca3, Stride: 1},
		{Lo: 0x1d173, Hi: 0x1d17a, Stride: 1},
		{Lo: 0xe0000, Hi: 0xe0fff, Stride: 1},
	},
}

// foldComponent is what one path component becomes on a file system that does
// not tell its spellings apart: Unicode normalisation form C, the ignorable
// code points removed, the full Unicode case folding ("ß" is "ss", "ς" is "σ",
// "ſ" is "s"), then the simple upper case and folding again (Windows compares
// through its upper-case table, which makes "ı" an "I"), form C again, and
// the trailing dots and spaces Windows strips removed.
func foldComponent(c string) string {
	s := norm.NFC.String(c)
	s = strings.Map(func(r rune) rune {
		if unicode.Is(defaultIgnorable, r) {
			return -1
		}
		return r
	}, s)
	s = cases.Fold().String(s)
	s = strings.Map(unicode.ToUpper, s)
	s = cases.Fold().String(s)
	s = norm.NFC.String(s)
	return strings.TrimRight(s, ". ")
}

// FoldKey is the name a case-insensitive or normalising file system (macOS
// HFS+/APFS, Windows NTFS) would give to ref, component by component (see
// foldComponent). Two refs with the same FoldKey are one file there, and a ref
// whose FoldKey is a directory of another's is a file and a directory there.
// The key is at most three times as long as ref.
func FoldKey(ref string) string {
	comps := strings.Split(ref, "/")
	for i, c := range comps {
		comps[i] = foldComponent(c)
	}
	return strings.Join(comps, "/")
}

// FoldCollision reports the first two commands whose refs differ but collide
// on a folding file system: the same FoldKey ("refs/heads/Main" and
// "refs/heads/main", the NFC and NFD spellings of an accented name, "ß" and
// "ss", a name with an ignorable code point or a trailing dot), or a FoldKey
// that is a directory of the other's ("refs/heads/A" and "refs/heads/a/b").
// Parse accepts such commands, as git on a case-sensitive file system does; a
// forge whose ref storage folds names refuses the request when this returns
// ok. It holds the keys of the commands (at most three times the size of the
// refs) and an index, and its time is that of a sort.
func (r *Request) FoldCollision() (a, b string, ok bool) {
	n := len(r.Commands)
	keys := make([]string, n)
	idx := make([]int32, n)
	for i, c := range r.Commands {
		keys[i], idx[i] = FoldKey(c.Ref), int32(i)
	}
	slices.SortFunc(idx, func(x, y int32) int {
		if c := cmpRef(keys[x], keys[y]); c != 0 {
			return c
		}
		return cmp.Compare(x, y)
	})
	for k := 1; k < n; k++ {
		ia, ib := idx[k-1], idx[k]
		ra, rb := r.Commands[ia].Ref, r.Commands[ib].Ref
		if ra == rb {
			continue // the same ref twice is not a collision
		}
		if keys[ia] == keys[ib] || below(keys[ib], keys[ia]) {
			if ia > ib {
				ra, rb = rb, ra
			}
			return ra, rb, true
		}
	}
	return "", "", false
}
