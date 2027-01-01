package receivepack

// Round 5 of the adversarial review: repros, not part of the pull request.

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/go-vcs/gitproto/pktline"
)

func r5ccc(r rune) uint8 {
	var b [utf8.UTFMax]byte
	n := utf8.EncodeRune(b[:], r)
	return norm.NFD.Properties(b[:n]).CCC()
}

// r5Pairs: canonically equivalent spellings (two adjacent marks of different
// classes swapped), each with a real non-starter run of at most 30.
func r5Pairs() map[string][2]string {
	rep := strings.Repeat
	a, b := r4acute, r4below
	return map[string][2]string{
		"jamoV x29, 2 marks":       {rep("ᅡ", 29) + a + b, rep("ᅡ", 29) + b + a},
		"jamoT x29, 2 marks":       {rep("ᆨ", 29) + a + b, rep("ᆨ", 29) + b + a},
		"U+FF9E x29, 2 marks":      {rep("ﾞ", 29) + a + b, rep("ﾞ", 29) + b + a},
		"U+09BE x29, 2 marks":      {rep("া", 29) + a + b, rep("া", 29) + b + a},
		"x + jamoV x29, 2 marks":   {"x" + rep("ᅡ", 29) + a + b, "x" + rep("ᅡ", 29) + b + a},
		"LVT syllable, 30 marks":   {"각" + rep(a, 29) + b, "각" + b + rep(a, 29)},
		"LV syllable, 30 marks":    {"가" + rep(a, 29) + b, "가" + b + rep(a, 29)},
		"LVT syllable, 29 marks":   {"각" + rep(a, 28) + b, "각" + b + rep(a, 28)},
		"U+00A8 (compat), 30 mark": {"¨" + rep(a, 29) + b, "¨" + b + rep(a, 29)},
		"control: e, 30 marks":     {"e" + rep(a, 29) + b, "e" + b + rep(a, 29)},
		"control: jamoV x28":       {rep("ᅡ", 28) + a + b, rep("ᅡ", 28) + b + a},
	}
}

func TestR5StreamSafeCountsStarters(t *testing.T) {
	for name, p := range r5Pairs() {
		ra, rb := "refs/heads/"+p[0], "refs/heads/"+p[1]
		ea, eb := CheckRefName(ra), CheckRefName(rb)
		ka, kb := FoldKey(ra), FoldKey(rb)
		t.Logf("%-28s accepted=%v/%v sameKey=%v cgjInKey=%v", name, ea == nil, eb == nil, ka == kb, strings.Contains(ka, "͏"))
		if ea == nil && eb == nil && ka != kb {
			// Through Parse and FoldCollision too.
			req, err := Parse(pktline.NewReader(bytes.NewReader(pktCommands([]string{ra, rb}))), Limits{})
			if err != nil {
				t.Errorf("%s: Parse: %v", name, err)
				continue
			}
			_, _, ok, err := req.FoldCollision()
			t.Errorf("SPLIT KEYS %s: Parse accepted both, FoldCollision ok=%v err=%v", name, ok, err)
		}
	}
}

func TestR5OracleStreamSafe(t *testing.T) {
	dir := fsOracleDir(t)
	for name, p := range r5Pairs() {
		oa, err := fsPut(dir, p[0], "a")
		if err != nil {
			t.Logf("%-28s first refused by fs: %v", name, err)
			continue
		}
		ob, err := fsPut(dir, p[1], "b")
		if err != nil {
			t.Logf("%-28s second refused by fs: %v", name, err)
			_ = os.Remove(filepath.Join(dir, p[0]))
			continue
		}
		one := oa == "a" && ob == "a"
		_ = os.Remove(filepath.Join(dir, p[0]))
		if !one {
			_ = os.Remove(filepath.Join(dir, p[1]))
		}
		ra, rb := "refs/heads/"+p[0], "refs/heads/"+p[1]
		acc := CheckRefName(ra) == nil && CheckRefName(rb) == nil
		same := FoldKey(ra) == FoldKey(rb)
		t.Logf("%-28s oneFile=%v accepted=%v sameKey=%v", name, one, acc, same)
		if one && acc && !same {
			t.Errorf("MISSED ALIAS on this file system: %s", name)
		}
	}
}

// Random canonically equivalent pairs: adjacent non-starters of different
// classes swapped, ASCII case flipped.
//
// This test and the three others that call t.Parallel only compute: they
// measure neither allocations nor time and replace no package variable. Go runs
// them once every sequential test is done, so they cannot disturb the tests
// that count allocations (allocOf reads a counter of the whole process).
func TestR5RandomEquivalentPairs(t *testing.T) {
	t.Parallel()
	alphabet := []rune{'a', 'E', 'x', 0x301, 0x301, 0x323, 0x323, 0x308, 0x345, 0x327, 0x200d, 0x34f, 0xad,
		0x1161, 0x11a8, 0xff9e, 0xac01, 0xe9, 0x1f82, 0x344, 0x9be, 0xa8, 0x3b1, 0xfe0f}
	quirk := map[rune]bool{0x1161: true, 0x11a8: true, 0xff9e: true, 0xac01: true, 0x9be: true, 0xa8: true, 0x1f82: true}
	rng := rand.New(rand.NewSource(5))
	var tried, accepted, split, splitNoQuirk int
	var shortest, shortestNoQuirk [2]string
	for i := 0; i < 400000; i++ {
		n := 2 + rng.Intn(40)
		s := make([]rune, n)
		for k := range s {
			if rng.Intn(3) > 0 {
				s[k] = []rune{0x301, 0x323, 0x308, 0x327, 0x345}[rng.Intn(5)]
			} else {
				s[k] = alphabet[rng.Intn(len(alphabet))]
			}
		}
		u := slicesClone(s)
		for k := 0; k < 6; k++ {
			j := rng.Intn(n - 1)
			x, y := r5ccc(u[j]), r5ccc(u[j+1])
			if x != 0 && y != 0 && x != y && u[j] != 0x344 && u[j+1] != 0x344 {
				u[j], u[j+1] = u[j+1], u[j]
			}
		}
		for k := range u {
			if u[k] == 'a' && rng.Intn(2) == 0 {
				u[k] = 'A'
			}
		}
		if string(s) == string(u) {
			continue
		}
		tried++
		ra, rb := "refs/heads/q"+string(s), "refs/heads/q"+string(u)
		if CheckRefName(ra) != nil || CheckRefName(rb) != nil {
			continue
		}
		accepted++
		if FoldKey(ra) == FoldKey(rb) {
			continue
		}
		split++
		if shortest[0] == "" || len(s) < utf8.RuneCountInString(shortest[0]) {
			shortest = [2]string{string(s), string(u)}
		}
		hasQuirk := false
		for _, r := range s {
			hasQuirk = hasQuirk || quirk[r]
		}
		if !hasQuirk {
			splitNoQuirk++
			if shortestNoQuirk[0] == "" || len(s) < utf8.RuneCountInString(shortestNoQuirk[0]) {
				shortestNoQuirk = [2]string{string(s), string(u)}
			}
		}
	}
	t.Logf("tried %d, both accepted %d, split keys %d (without a quirk rune: %d)", tried, accepted, split, splitNoQuirk)
	if split > 0 {
		t.Errorf("shortest split pair: %+q / %+q", shortest[0], shortest[1])
	}
	if splitNoQuirk > 0 {
		t.Errorf("shortest split pair without quirk runes: %+q / %+q", shortestNoQuirk[0], shortestNoQuirk[1])
	}
}

func slicesClone(s []rune) []rune { return append([]rune(nil), s...) }

// Which code points does x/text count towards the 30 that hasLongMarkRun does
// not? Observed, not read from the tables: 29 copies of r, then acute+below
// against below+acute.
func TestR5WhichStartersCount(t *testing.T) {
	t.Parallel()
	var found []rune
	refused := 0
	for r := rune(0x80); r <= 0x1ffff; r++ {
		if r5ccc(r) != 0 || unicode.Is(defaultIgnorable, r) || !utf8.ValidRune(r) {
			continue
		}
		if CheckRefName("refs/heads/q"+string(r)) != nil {
			continue
		}
		p := strings.Repeat(string(r), 29)
		ra, rb := "refs/heads/q"+p+r4acute+r4below, "refs/heads/q"+p+r4below+r4acute
		if CheckRefName(ra) != nil || CheckRefName(rb) != nil {
			refused++
			continue
		}
		if FoldKey(ra) != FoldKey(rb) {
			found = append(found, r)
		}
	}
	t.Logf("%d starters split an accepted 2-mark pair after 29 copies; %d pairs refused", len(found), refused)
	if len(found) != 0 {
		t.Errorf("accepted split pairs for starters %U", found[:min(len(found), 40)])
	}
	// 143 starters under Unicode 17 (Go 1.27), 137 under Unicode 16 (Go 1.26):
	// the number moves with the tables, a floor keeps the test from passing empty.
	if refused < 100 {
		t.Errorf("only %d starter pairs refused, want at least 100", refused)
	}
}

// Does the pipeline ever leave more non-starters than NFD had, and is every
// default-ignorable a starter?
func TestR5PipelineNonStarterCounts(t *testing.T) {
	t.Parallel()
	f := newFolder()
	count := func(s string) (n int) {
		for _, r := range s {
			if r5ccc(r) != 0 {
				n++
			}
		}
		return n
	}
	var more, ign int
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		if unicode.Is(defaultIgnorable, r) {
			if r5ccc(r) != 0 {
				ign++
				t.Logf("ignorable non-starter %U", r)
			}
			continue
		}
		in, out := count(norm.NFD.String(string(r))), count(f.pipeline(string(r)))
		if out > in {
			more++
			if more < 20 {
				t.Logf("%U: %d non-starters in NFD, %d in the key", r, in, out)
			}
		}
	}
	t.Logf("more non-starters after the pipeline: %d code points; ignorable non-starters: %d", more, ign)
}

// U+0345 becomes a starter when folded: an ignorable between it and a mark keeps
// the first NFD from reordering. Is any ignorable ignored by this file system?
func TestR5OracleIgnorables(t *testing.T) {
	dir := fsOracleDir(t)
	var ignored []rune
	var checked int
	for r := rune(0); r <= 0xe0fff; r++ {
		if !unicode.Is(defaultIgnorable, r) {
			continue
		}
		if _, err := fsPut(dir, "ab", "plain"); err != nil {
			t.Fatal(err)
		}
		owner, err := fsPut(dir, "a"+string(r)+"b", "ign")
		if err == nil {
			checked++
			if owner == "plain" {
				ignored = append(ignored, r)
			} else {
				_ = os.Remove(filepath.Join(dir, "a"+string(r)+"b"))
			}
		}
		_ = os.Remove(filepath.Join(dir, "ab"))
	}
	t.Logf("%d ignorables accepted as file names, %d ignored by the file system: %U", checked, len(ignored), ignored[:min(len(ignored), 40)])
	// The three spellings around U+0345.
	for _, ig := range []string{"‍", "͏", "­", "️"} {
		x := "ᾳ" + ig + "́"
		y := "ᾴ"
		ox, err1 := fsPut(dir, x, "x")
		oy, err2 := fsPut(dir, y, "y")
		t.Logf("%+q vs %+q: owners %q %q (%v %v), sameKey=%v", x, y, ox, oy, err1, err2, FoldKey("refs/heads/"+x) == FoldKey("refs/heads/"+y))
		if err1 == nil && err2 == nil && oy == "x" && FoldKey("refs/heads/"+x) != FoldKey("refs/heads/"+y) {
			t.Errorf("MISSED ALIAS with ignorable %+q", ig)
		}
		_ = os.Remove(filepath.Join(dir, x))
		_ = os.Remove(filepath.Join(dir, y))
	}
}

// FoldKey refuses nothing: it must not panic either.
func TestR5FoldKeyDoesNotPanic(t *testing.T) {
	t.Parallel()
	alphabet := []rune{'a', '/', '.', ' ', 0x301, 0x323, 0x345, 0x1161, 0x11a8, 0xac01, 0xff9e, 0x344, 0x1f82, 0x34f, 0xccb, 0xfdfa, 0x1d160, 0xfffd, 0x10ffff}
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 200000; i++ {
		n := rng.Intn(120)
		s := make([]rune, n)
		for k := range s {
			s[k] = alphabet[rng.Intn(len(alphabet))]
		}
		_ = FoldKey(string(s))
	}
	for _, s := range []string{"각" + strings.Repeat("́", 200), strings.Repeat("ᅡ", 500), strings.Repeat("̈́", 500), "\xff\xfe" + strings.Repeat("́", 64)} {
		_ = FoldKey(s)
	}
}

// Wall time of an accepted request of the worst shape under the default limits.
func TestR5AcceptedWorstCaseTime(t *testing.T) {
	unit := "e" + strings.Repeat(r4acute+r4below, 15)
	var refs []string
	for i := 0; i < 8000; i++ {
		tag := []byte{byte('a' + i%26), byte('a' + i/26%26), byte('a' + i/676%26)}
		refs = append(refs, "refs/heads/"+strings.Repeat(unit, 15)+string(tag))
	}
	in := pktCommands(refs)
	t0 := time.Now()
	req, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{})
	t1 := time.Now()
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	_, _, ok, err := req.FoldCollision()
	t.Logf("request %d bytes: Parse %v, FoldCollision %v (ok=%v err=%v), charged %d", len(in), t1.Sub(t0), time.Since(t1), ok, err, req.mem.used)
}
