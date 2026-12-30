package receivepack

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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

// folder holds the one case folder a whole key (or a whole FoldCollision)
// uses: cases.Fold() allocates its transformer on every call, which cost a
// request of "/x/x/x..." 240 times its size.
type folder struct{ fold cases.Caser }

func newFolder() *folder { return &folder{fold: cases.Fold()} }

// folderBytes is charged for a folder (measured: about 2 kB).
const folderBytes = 4096

// transientFactor is charged, per byte of a ref that is not ASCII, for the
// copies the pipeline makes of it (normalisation, ignorable removal, two
// foldings, upper case, normalisation: at most 6 copies of up to 3 times its
// size), and given back once the component is done.
const transientFactor = 24

// keyFactor bounds the growth of a key over its ref: the worst single code
// point (a Hangul LVT syllable, U+0390, U+1F82...) grows threefold under the
// pipeline below, and every step maps code points one by one (a test measures
// it over all of Unicode).
const keyFactor = 3

// asciiFold appends c, an ASCII component, folded: ASCII upper case is the
// one thing the pipeline changes in it (and the trailing dots and spaces).
func asciiFold(dst []byte, c string) []byte {
	c = strings.TrimRight(c, ". ")
	for i := 0; i < len(c); i++ {
		b := c[i]
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		dst = append(dst, b)
	}
	return dst
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// foldComponent is what one path component becomes on a file system that does
// not tell its spellings apart: the canonical caseless match of the Unicode
// Standard (section 3.13, D145: "NFD(toCasefold(NFD(X)))", with the full case
// folding of CaseFolding.txt: "ß" is "ss", "ς" is "σ", "ſ" is "s", and U+0345
// folds to "ι", which is why the first normalisation is NFD and not NFC), with
// the ignorable code points removed, then the simple upper case and the
// folding again (Windows compares through its upper-case table, which makes
// "ı" an "I"), the normalisation again, and the trailing dots and spaces
// Windows strips removed.
func (f *folder) component(c string) string {
	return strings.TrimRight(f.pipeline(c), ". ")
}

// pipeline is foldComponent without the trimming. Every step maps code points
// one by one or leaves '/' (a starter that nothing folds, orders or removes)
// alone, so it can run on a whole ref at once: the allocations are then those
// of one ref, not of every component.
func (f *folder) pipeline(s string) string {
	s, _ = f.pipelineCGJ(s)
	return s
}

// cgj is U+034F COMBINING GRAPHEME JOINER, which x/text inserts to keep a text
// Stream-Safe (UAX #15, section 13) and which no later step reorders across.
const cgj = "͏"

// pipelineCGJ is pipeline, which also reports whether one of its normalisations
// holds a U+034F: one in the input (an ignorable that blocks the reordering of
// the marks around it) or one the normaliser inserted, which it does after 30
// non-starters but also after a count that adds some starters (jamo V and T,
// U+09BE-class vowel signs, U+FF9E, U+FF9F, compatibility decompositions,
// precomposed Hangul), so that only the normaliser itself can say. Two orders
// of a run are one name on a file system (APFS) and two keys when it did.
func (f *folder) pipelineCGJ(s string) (string, bool) {
	cg := false
	s = norm.NFD.String(s)
	cg = cg || strings.Contains(s, cgj)
	s = strings.Map(func(r rune) rune {
		if unicode.Is(defaultIgnorable, r) {
			return -1
		}
		return r
	}, s)
	s = f.fold.String(s)
	s = strings.Map(unicode.ToUpper, s)
	s = f.fold.String(s)
	// The closing NFD of D145. Checked over every code point with a mark of
	// every kind before or after it (Unicode 17, x/text v0.44.0, whose
	// cases and norm packages are unchanged in v0.45.0), it never changes
	// anything here: folding maps a code point already in NFD to code points
	// in NFD. It stays because the standard states it and a later
	// Unicode may need it; no input can tell it from its absence today.
	s = norm.NFD.String(s)
	return s, cg || strings.Contains(s, cgj)
}

// foldRefusal is the part of CheckRefName that asks the fold. For a name that
// is not ASCII it runs the pipeline once and refuses (a) a name whose
// normalisation holds a U+034F (see pipelineCGJ) and (b) a name one of whose
// FOLDED components is one the component rules refuse: a file system that folds
// "main.LOCK" or "main.loc<U+212A>" onto "main.lock" makes it the lock file of
// "main". It allocates, cumulatively over its steps, under 64 times len(name)
// for a name of 256 bytes or more (a shorter one pays mostly the fixed cost of
// the folder, about 4 KiB) (measured: 56.9x for U+16126 at 10943-10999 bytes,
// the worst of a dense scan, TestCheckRefNameCumulativeAllocationDenseScan; the
// factor is not monotonic in the length; the name is refused, but only after
// the allocation), of which about 9-13 times is live at once (MODELLED by
// TestCheckRefNameLiveBytesWithinDoc, not measured; transientFactor, 24, is
// what a caller charges). None is
// retained and no budget is charged for it: CheckRefName has none. An ASCII
// name allocates nothing.
func foldRefusal(name string) error {
	if isASCII(name) {
		return nil
	}
	key, cg := newFolder().pipelineCGJ(name)
	if cg {
		return errors.New("U+034F, or a run of marks long enough for the normaliser to insert one")
	}
	for rest := key; ; {
		comp, tail, more := strings.Cut(rest, "/")
		if why := badComponent(strings.TrimRight(comp, ". ")); why != "" {
			return errors.New("after folding, " + why)
		}
		if !more {
			return nil
		}
		rest = tail
	}
}

// appendKey appends the key of ref to dst. charge, if not nil, is told the
// bytes about to be allocated for the copies of a ref that is not ASCII (and
// may refuse); give is told when they are free again.
func (f *folder) appendKey(dst []byte, ref string, charge func(int64) error, give func(int64)) ([]byte, error) {
	whole, ascii := ref, isASCII(ref)
	if !ascii {
		n := int64(transientFactor) * int64(len(ref))
		if charge != nil {
			if err := charge(n); err != nil {
				return dst, err
			}
		}
		whole = f.pipeline(ref)
		if give != nil {
			defer give(n)
		}
	}
	for rest := whole; ; {
		end := strings.IndexByte(rest, '/')
		last := end < 0
		if last {
			end = len(rest)
		}
		if comp := rest[:end]; ascii {
			dst = asciiFold(dst, comp)
		} else {
			dst = append(dst, strings.TrimRight(comp, ". ")...)
		}
		if last {
			return dst, nil
		}
		dst = append(dst, '/')
		rest = rest[end+1:]
	}
}

// FoldKey is the name a case-insensitive or normalising file system (macOS
// HFS+/APFS, Windows NTFS) would give to ref, component by component (see
// folder.component). Two refs with the same FoldKey are one file there, and a
// ref whose FoldKey is a directory of another's is a file and a directory
// there. The key is at most three times as long as ref.
//
// FoldKey REFUSES NOTHING: it folds any string, and it folds with the Unicode
// tables of the toolchain that built the binary (unicode.Version), so it is
// blind to a code point added by a later Unicode, and x/text puts a U+034F
// where its Stream-Safe counter says (UAX #15 section 13: after 30
// non-starters, and for some starters too) where a file system may reorder
// marks across it. The refusals that make its keys sound are CheckRefName's (so
// Parse's): a code point unassigned in the build's tables, a default-ignorable
// code point, and a name whose normalisation x/text would cut with a U+034F.
// Call FoldKey on names that passed it.
//
// A key is NEVER to be persisted: it depends on the toolchain's Unicode tables
// (U+A7DC folds to U+019B under Unicode 16 and not before). Compute it again
// from the ref name, and check the refs already stored with CheckRefName.
func FoldKey(ref string) string {
	f := newFolder()
	key, _ := f.appendKey(make([]byte, 0, len(ref)), ref, nil, nil)
	return string(key)
}

// FoldCollision reports the first two commands whose refs differ but collide
// on a folding file system: the same FoldKey ("refs/heads/Main" and
// "refs/heads/main", the NFC and NFD spellings of an accented name, "ß" and
// "ss", a name with an ignorable code point or a trailing dot), or a FoldKey
// that is a directory of the other's ("refs/heads/A" and "refs/heads/a/b").
// Parse accepts such commands, as git on a case-sensitive file system does; a
// forge whose ref storage folds names refuses the request when this returns
// ok.
//
// It draws on the budget and the deadline of the Parse that made the request
// (Limits.MaxMemoryBytes, Limits.Timeout): it charges the keys (at most three
// times the size of the refs), the index and its working copies BEFORE
// allocating them, gives them back when it returns, and returns a
// *ProtocolError when the budget or the time is out (a deadline passed by the
// time it has finished is an error too, never a late answer). A Request that
// Parse did not make carries neither: it is refused with a *ProtocolError.
// Its time is that of a sort. It is not safe to call from two goroutines at once.
func (r *Request) FoldCollision() (a, b string, ok bool, err error) {
	mem, deadline := r.mem, r.deadline
	if mem == nil {
		// A Request that Parse did not make carries no budget and no deadline.
		// It used to be given a fresh 64 MiB and 30 s on every call, which
		// slipped past the operator's limits: refused instead.
		return "", "", false, protoErr("FoldCollision needs a Request made by Parse (it carries the request's budget and deadline)")
	}
	n := len(r.Commands)
	// Charge everything that outlives a key: the key bytes (upper bound), a
	// string header and an index entry per command, and the folder.
	// The scratch buffer a key is built in grows by doubling: twice the
	// longest key.
	total, longest := int64(folderBytes), 0
	for _, c := range r.Commands {
		total += keyFactor*int64(len(c.Ref)) + 16 + 4
		longest = max(longest, len(c.Ref)) // no overflow: a Request holds its refs in memory
	}
	total += 2 * keyFactor * int64(longest)
	if err := mem.charge(total); err != nil {
		return "", "", false, err
	}
	defer mem.release(total)
	f := newFolder()
	keys := make([]string, n)
	idx := make([]int32, n)
	buf := make([]byte, 0, 256)
	for i, c := range r.Commands {
		if overdue(deadline) {
			return "", "", false, errFoldTime
		}
		var kerr error
		buf, kerr = f.appendKey(buf[:0], c.Ref, mem.charge, mem.release)
		if kerr != nil {
			return "", "", false, kerr
		}
		keys[i], idx[i] = string(buf), int32(i)
	}
	slices.SortFunc(idx, func(x, y int32) int {
		if c := cmpRef(keys[x], keys[y]); c != 0 {
			return c
		}
		return cmp.Compare(x, y)
	})
	for k := 1; k < n && !ok; k++ {
		ia, ib := idx[k-1], idx[k]
		ra, rb := r.Commands[ia].Ref, r.Commands[ib].Ref
		if ra == rb {
			continue // the same ref twice is not a collision
		}
		if keys[ia] == keys[ib] || below(keys[ib], keys[ia]) {
			if ia > ib {
				ra, rb = rb, ra
			}
			a, b, ok = ra, rb, true
		}
	}
	// A deadline overrun is an error, never a late answer (a collision found
	// after the deadline included).
	if overdue(deadline) {
		return "", "", false, errFoldTime
	}
	return a, b, ok, nil
}

// clockNow is time.Now behind a variable: a test moves the deadline across the
// phases of a call, which no real clock does reproducibly.
var clockNow = time.Now

var errFoldTime = protoErr("fold check not done within the time limit")

// overdue reports a deadline that has passed (a zero deadline never does).
func overdue(deadline time.Time) bool {
	return !deadline.IsZero() && clockNow().After(deadline)
}
