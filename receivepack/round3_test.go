package receivepack

// Regression tests for round 3 of the security review of this package.
//
// Bibliography, opened for this change:
//   - CaseFolding.txt, Unicode 17.0.0 (testdata/ucd/CaseFolding-17.0.0.txt, the
//     file as published, status C and F lines);
//   - The Unicode Standard, section 3.13 "Default Case Algorithms": D145,
//     canonical caseless matching, NFD(toCasefold(NFD(X)));
//   - UAX #15, Unicode Normalization Forms.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/go-vcs/gitproto/pktline"
)

// ---- fold: canonical caseless matching -------------------------------------

type cfEntry struct {
	code    rune
	status  string
	mapping string
}

// caseFolding reads the C and F lines of CaseFolding.txt (17.0.0).
func caseFolding(t *testing.T) []cfEntry {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "ucd", "CaseFolding-17.0.0.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []cfEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := sc.Text()
		if l == "" || l[0] == '#' {
			continue
		}
		fields := strings.Split(l, ";")
		if len(fields) < 3 {
			t.Fatalf("line %q", l)
		}
		status := strings.TrimSpace(fields[1])
		if status != "C" && status != "F" { // S is simple, T is Turkic
			continue
		}
		c, err := strconv.ParseUint(strings.TrimSpace(fields[0]), 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		var m strings.Builder
		for _, h := range strings.Fields(fields[2]) {
			v, err := strconv.ParseUint(h, 16, 32)
			if err != nil {
				t.Fatal(err)
			}
			m.WriteRune(rune(v))
		}
		out = append(out, cfEntry{rune(c), status, m.String()})
	}
	if len(out) < 1500 {
		t.Fatalf("only %d C+F case folding entries read", len(out))
	}
	return out
}

// caseless is D145, canonical caseless matching: NFD(toCasefold(NFD(X))).
func caseless(fold map[rune]string, s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if m, ok := fold[r]; ok {
			b.WriteString(m)
		} else {
			b.WriteRune(r)
		}
	}
	return norm.NFD.String(b.String())
}

// alphabet is every code point that interacts with U+0345 (iota subscript),
// the final-sigma-like and dotted special foldings, and the marks that
// reorder under NFD.
var alphabet = []string{"α", "Α", "ι", "Ι", "ᾳ", "ᾼ", "ͅ", "̇", "́", "̣", "ᾴ", "ά", "̓", "ᾀ", "s", "ſ", "̈", "ΐ", "i", "İ"}

func alphabetStrings() []string {
	var all []string
	for _, a := range alphabet {
		all = append(all, a)
		for _, b := range alphabet {
			all = append(all, a+b)
			for _, c := range alphabet {
				all = append(all, a+b+c)
			}
		}
	}
	return all
}

// TestFoldKeyIsCanonicalCaselessMatch: two strings that match under D145 get
// one FoldKey. The round-3 review found eight classes split (U+0345 needs NFD
// before the folding, not NFC).
func TestFoldKeyIsCanonicalCaselessMatch(t *testing.T) {
	fold := map[rune]string{}
	for _, e := range caseFolding(t) {
		fold[e.code] = e.mapping
	}
	classes := map[string][]string{}
	all := alphabetStrings()
	for _, s := range all {
		k := caseless(fold, s)
		classes[k] = append(classes[k], s)
	}
	if len(all) != 8420 || len(classes) != 3305 {
		t.Fatalf("%d strings, %d classes: the alphabet moved", len(all), len(classes))
	}
	for _, m := range classes {
		f0 := FoldKey("refs/heads/" + m[0])
		for _, s := range m[1:] {
			if k := FoldKey("refs/heads/" + s); k != f0 {
				t.Errorf("canonical caseless match, two FoldKeys: %+q and %+q -> %+q / %+q", m[0], s, f0, k)
				break
			}
		}
	}
}

// TestFoldKeyRoundThreePairs are the pairs the review reproduced on APFS: one
// file there.
func TestFoldKeyRoundThreePairs(t *testing.T) {
	for _, p := range [][2]string{
		{"ᾳ̇", "α̇ι"},
		{"ᾴ́", "Ά́ͅ"},
		{"ᾴ́", "Ά́ͅ"},
		{"ᾳ̇", "α̇ι"},
		{"ᾳ̇", "Α̇Ι"},
	} {
		a, b := FoldKey("refs/heads/x"+p[0]), FoldKey("refs/heads/x"+p[1])
		if a != b {
			t.Errorf("%+q and %+q: keys %+q / %+q", p[0], p[1], a, b)
		}
		req := foldReq("refs/heads/x"+p[0], "refs/heads/x"+p[1])
		if _, _, ok, err := req.FoldCollision(); err != nil || !ok {
			t.Errorf("%+q and %+q: FoldCollision %v %v", p[0], p[1], ok, err)
		}
	}
}

// TestFoldKeyCaseFoldingTxt: every C and F entry of CaseFolding.txt folds to
// its mapping, in any normalisation form of either side.
//
// FoldKey folds with golang.org/x/text/cases, whose tables follow the Unicode
// version of the toolchain (CI's Go 1.26.0 predates the code points that
// Unicode 16 and 17 added, U+1C89, U+A7CB...): on a toolchain whose own
// unicode.Version is not the file's, an entry the tables do not know (they leave
// the code point as it is) is skipped and logged, never an entry they know.
func TestFoldKeyCaseFoldingTxt(t *testing.T) {
	const fileVersion = "17.0.0"
	skipped := 0
	for _, e := range caseFolding(t) {
		if !utf8.ValidRune(e.code) {
			continue
		}
		if unicode.Version != fileVersion && cases.Fold().String(string(e.code)) == string(e.code) {
			skipped++
			continue
		}
		want := FoldKey("refs/heads/x" + e.mapping + "y")
		for _, form := range []norm.Form{norm.NFC, norm.NFD} {
			if got := FoldKey("refs/heads/x" + form.String(string(e.code)) + "y"); got != want {
				t.Errorf("U+%04X (%v) -> %+q, its folding %+q gives %+q", e.code, form, got, e.mapping, want)
			}
		}
	}
	t.Logf("toolchain Unicode %s: %d entries unknown to the tables, skipped", unicode.Version, skipped)
}

// TestFoldKeyGrowthIsThreefold holds the documented bound (a key is at most
// three times its ref) over every code point, and the ASCII fast path equal
// to the general pipeline.
func TestFoldKeyGrowthIsThreefold(t *testing.T) {
	f := newFolder()
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) || r == '/' {
			continue
		}
		s := "x" + string(r) + "y"
		if k := FoldKey(s); len(k) > keyFactor*len(s) {
			t.Fatalf("U+%04X: key %+q is %d bytes for %d", r, k, len(k), len(s))
		}
		if r < utf8.RuneSelf {
			// the fast path against the pipeline, for every ASCII byte,
			// alone and in the trailing position that is trimmed
			for _, c := range []string{string(r), "a" + string(r), string(r) + "a"} {
				got := string(asciiFold(nil, c))
				if want := f.component(c); got != want {
					t.Fatalf("ASCII %+q: fast path %+q, pipeline %+q", c, got, want)
				}
			}
		}
	}
}

// TestFoldKeyWholeRefEqualsPerComponent: running the pipeline over a whole ref
// is the same as running it on every component and joining.
func TestFoldKeyWholeRefEqualsPerComponent(t *testing.T) {
	f := newFolder()
	pieces := append([]string{"/", "/", ".", " ", "A", "x", "‌", "ß", "\U0001d160"}, alphabet...)
	n := 0
	var walk func(prefix string, depth int)
	walk = func(prefix string, depth int) {
		if depth == 0 {
			var comps []string
			for _, c := range strings.Split(prefix, "/") {
				comps = append(comps, f.component(c))
			}
			if got, want := FoldKey(prefix), strings.Join(comps, "/"); got != want {
				t.Fatalf("%+q: %+q, per component %+q", prefix, got, want)
			}
			n++
			return
		}
		for _, p := range pieces {
			walk(prefix+p, depth-1)
		}
	}
	walk("", 1)
	walk("", 2)
	walk("", 3)
	if n < 10000 {
		t.Fatalf("%d refs", n)
	}
}

// TestFoldKeyIgnorableTagsRange: U+E0000..U+E0FFF are Default_Ignorable_Code_Point
// (DerivedCoreProperties.txt), tags and variation selectors included.
func TestFoldKeyIgnorableTagsRange(t *testing.T) {
	for _, r := range []rune{0xe0000, 0xe0001, 0xe0020, 0xe007f, 0xe0100, 0xe01ef, 0xe01f0, 0xe0800, 0xe0fff} {
		if k := FoldKey("refs/heads/a" + string(r) + "b"); k != "refs/heads/ab" {
			t.Errorf("U+%X not ignored: %+q", r, k)
		}
	}
	for _, r := range []rune{0xdffff, 0xe1000} {
		if k := FoldKey("refs/heads/a" + string(r) + "b"); k == "refs/heads/ab" {
			t.Errorf("U+%X ignored", r)
		}
	}
}

// TestFoldKeyBothNormalisations pins the first NFD of D145 (NFC, or none, makes
// U+1FB3 U+0307 and U+03B1 U+0307 U+03B9 keep different mark orders) and that
// keys are in NFD. The closing NFD is redundant today: no input distinguishes
// it from its absence (see folder.pipeline), so no test can kill that mutant.
func TestFoldKeyBothNormalisations(t *testing.T) {
	f := newFolder()
	// first NFD: the marks of the input are reordered before the folding
	if a, b := f.component("ᾳ̇"), f.component("α̇ι"); a != b {
		t.Errorf("first normalisation: %+q / %+q", a, b)
	}
	// last NFD: the key is in NFD (a precomposed folding is decomposed)
	for _, s := range []string{"ΐ", "ᾷ", "שּׁ", "ẛ"} {
		if k := f.component(s); !norm.NFD.IsNormalString(k) {
			t.Errorf("key of U+%04X is not in NFD: %+q", []rune(s)[0], k)
		}
	}
	// and the two together
	if a, b := f.component("ᾴ́"), f.component("Ά́ͅ"); a != b {
		t.Errorf("both normalisations: %+q / %+q", a, b)
	}
}

// ---- fold: the file system of this machine as the oracle -------------------

// fsOracleDir returns the directory of the file-system oracle: set
// GITPROTO_FSDIR to a directory on a case-insensitive, normalisation-insensitive
// file system (macOS APFS, the default). The test skips when it is unset or
// when the file system is case-sensitive.
//
// The oracle: every string below is created as a file name (O_EXCL); a create
// that finds the name taken names the file that owns it, an alias for this file
// system. Every alias pair must have ONE FoldKey (0 missed). The reverse (one
// FoldKey, two files) is conservative and is only counted.
func fsOracleDir(t *testing.T) string {
	dir := os.Getenv("GITPROTO_FSDIR")
	if dir == "" {
		t.Skip("GITPROTO_FSDIR not set")
	}
	dir = filepath.Join(dir, fmt.Sprintf("oracle-%d", os.Getpid()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "CaseProbe"), []byte("p"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cASEpROBE")); err != nil {
		t.Skipf("the file system of %s is case-sensitive", dir)
	}
	return dir
}

// fsPut creates name holding content, or returns the content of the file that
// already owns the name.
func fsPut(dir, name, content string) (owner string, err error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		_, werr := f.WriteString(content)
		return content, errors.Join(werr, f.Close())
	}
	if errors.Is(err, os.ErrExist) {
		b, rerr := os.ReadFile(filepath.Join(dir, name))
		return string(b), rerr
	}
	return "", err
}

func TestFoldKeyAgainstTheFileSystem(t *testing.T) {
	dir := fsOracleDir(t)
	all := alphabetStrings()
	index := map[string]int{}
	var created, aliases, missed int
	for i, s := range all {
		if _, dup := index[s]; dup {
			continue
		}
		owner, err := fsPut(dir, s, strconv.Itoa(i))
		if err != nil {
			t.Fatalf("%+q: %v", s, err)
		}
		if owner == strconv.Itoa(i) {
			created++
			index[s] = i
			continue
		}
		j, err := strconv.Atoi(owner)
		if err != nil {
			t.Fatalf("%+q: owner %q", s, owner)
		}
		aliases++
		if a, b := FoldKey("refs/heads/"+s), FoldKey("refs/heads/"+all[j]); a != b {
			missed++
			t.Errorf("MISSED ALIAS: %+q and %+q are one file here, keys %+q / %+q", s, all[j], a, b)
		}
	}
	// The reverse direction (one FoldKey, two files here) is conservative and
	// is not asserted.
	t.Logf("alphabet: %d strings, %d files created, %d aliases, %d missed", len(all), created, aliases, missed)
	if aliases == 0 {
		t.Fatal("the file system found no alias: not the oracle it should be")
	}
	if missed != 0 {
		t.Fatalf("%d aliases missed", missed)
	}
}

func TestFoldKeyAgainstTheFileSystemRunes(t *testing.T) {
	dir := fsOracleDir(t)
	if _, err := fsPut(dir, "xy", ""); err != nil {
		t.Fatal(err)
	}
	var created, aliases, missed int
	for r := rune(0x21); r <= 0x1ffff; r++ {
		if !utf8.ValidRune(r) || r == '/' || r == ':' {
			continue
		}
		if unicode.Is(unicode.Han, r) || (r >= 0xac00+64 && r <= 0xd7a3) {
			continue
		}
		if !unicode.IsGraphic(r) && !unicode.Is(unicode.Cf, r) && !unicode.Is(defaultIgnorable, r) {
			continue
		}
		owner, err := fsPut(dir, "x"+string(r)+"y", string(r))
		if err != nil {
			continue // a name the file system refuses
		}
		if owner == string(r) {
			created++
			continue
		}
		aliases++
		if FoldKey("refs/heads/x"+owner+"y") != FoldKey("refs/heads/x"+string(r)+"y") {
			missed++
			t.Errorf("MISSED ALIAS: U+%04X is the file of %+q here", r, owner)
		}
	}
	t.Logf("runes: %d files created, %d aliases, %d missed", created, aliases, missed)
	if aliases == 0 {
		t.Fatal("the file system found no alias")
	}
}

// ---- FoldCollision: one budget, one deadline -------------------------------

func allocOf(f func()) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

func foldShapes() map[string][]string {
	mk := func(n, size int, unit string) []string {
		var out []string
		for i := 0; i < n; i++ {
			var sb strings.Builder
			fmt.Fprintf(&sb, "refs/heads/%06d", i)
			for sb.Len()+len(unit) <= size {
				sb.WriteString(unit)
			}
			out = append(out, sb.String())
		}
		return out
	}
	return map[string][]string{
		"slash /x":       mk(9000, 800, "/x"),
		"ascii upper":    mk(9000, 800, "X"),
		"U+1D160":        mk(9000, 800, "\U0001d160"),
		"U+0587":         mk(9000, 800, "և"),
		"slash+U+1D160":  mk(9000, 800, "/\U0001d160"),
		"marks e+30x301": mk(9000, 800, "e"+strings.Repeat("́", 30)),
	}
}

// foldAllocBounds: allocated bytes over request bytes, per shape. Measured:
// slash 1.035, ascii 1.035, marks 5.24, U+0587 18.82, slash+U+1D160 26.48,
// U+1D160 29.09.
//
// The non-ASCII ratios measure the copies golang.org/x/text makes (cases, norm),
// measured against x/text v0.44.0 and again, on 2026-12-30, against v0.45.0
// (xtextMeasured below), with the same ratios: a new x/text may move them with
// no change here, and TestFoldBoundsAreMeasuredAgainstThisXText then fails and
// says to re-measure. The ASCII bounds do not depend on x/text.
var foldAllocBounds = map[string]float64{
	"slash /x":       1.06,
	"ascii upper":    1.06,
	"marks e+30x301": 5.35,
	"U+0587":         19.2,
	"slash+U+1D160":  27.0,
	"U+1D160":        29.8,
}

// xtextMeasured is the golang.org/x/text version foldAllocBounds and
// foldTotalBounds were measured against.
const xtextMeasured = "v0.45.0"

// TestFoldBoundsAreMeasuredAgainstThisXText fails when the x/text this build
// links (go.mod's requirement, or its replacement) is not the one the
// non-ASCII bounds were measured against.
func TestFoldBoundsAreMeasuredAgainstThisXText(t *testing.T) {
	const remeasure = "re-measure the bounds (TestFoldCollisionAllocationIsBounded, TestFoldCollisionPerRefBound), then update xtextMeasured and the comment on foldAllocBounds"
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("no build info in this test binary, so the linked x/text version is unknown: " + remeasure)
	}
	// What is linked is the replacement, if there is one.
	var linked, path string
	for _, d := range bi.Deps {
		if d.Path == "golang.org/x/text" {
			linked, path = d.Version, d.Path
			if d.Replace != nil {
				linked, path = d.Replace.Version, d.Replace.Path
			}
		}
	}
	if path == "" {
		// A test binary built by some toolchains (go1.26 on CI) carries no
		// dependency list: the build list the go command resolves is the same
		// answer, replace directives included.
		out, err := exec.Command("go", "list", "-m", "-json", "golang.org/x/text").Output()
		if err != nil {
			// An environment failure (no go binary, no module cache, no
			// network), not a refusal of the version: say so, with go's stderr.
			var stderr []byte
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				stderr = ee.Stderr
			}
			t.Fatalf("ENVIRONMENT, not a version refusal: the linked x/text version cannot be determined (no dependency in the build info, and go list failed: %v, stderr: %s); once the environment is fixed: %s", err, stderr, remeasure)
		}
		var m struct {
			Path, Version string
			Replace       *struct{ Path, Version string }
		}
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("go list -m -json golang.org/x/text: %v: %s", err, remeasure)
		}
		linked, path = m.Version, m.Path
		if m.Replace != nil {
			linked, path = m.Replace.Version, m.Replace.Path
		}
	}
	if path != "golang.org/x/text" || linked != xtextMeasured {
		t.Fatalf("%s %q is linked but the fold allocation bounds were measured against golang.org/x/text %s: %s", path, linked, xtextMeasured, remeasure)
	}
}

// foldTotalBounds: TOTAL bytes allocated by FoldCollision over 9000 refs of 17
// bytes plus a suffix, where the fixed cost of a ref is most of the allocation.
// Each total was measured on 2026-11-30 (x/text v0.44.0, go1.27.4, arm64; 44.9,
// 1276.9, 1324.9 and 636.9 bytes per ref; the noise is at most 1 byte per ref
// across go1.26/1.27, arm64/amd64 and -race) and the bound is that total plus
// foldSlackPerRef bytes per ref, compared without integer division. An
// uncharged allocation of 8 bytes or more per ref, anywhere in the call, goes
// red on every shape it touches (one in the non-ASCII pipeline only on the
// non-ASCII shapes). Under 4 bytes per ref, or an allocation per ref that Go's
// size classes round to 0, is not caught. Measured again on 2026-12-30 (x/text
// v0.45.0, go1.27.5, arm64): each total within 112 bytes of the one below, so
// the totals are kept.
const foldSlackPerRef = 4

var foldTotalBounds = []struct {
	name, suffix string
	total        int64
}{
	{"ascii", "", 404432},
	{"e-acute", "é", 11492528},
	{"U+1D160", "\U0001d160", 11924528},
	{"U+0587", "և", 5732528},
}

// TestFoldCollisionPerRefBound: the per-shape ratio bounds above are over refs of
// 800 bytes, where a per-ref allocation of a few dozen bytes is lost (an extra
// make([]byte, 80) after the non-ASCII pipeline left every shape green).
func TestFoldCollisionPerRefBound(t *testing.T) {
	const n = 9000
	for _, c := range foldTotalBounds {
		refs := make([]string, n)
		for i := range refs {
			refs[i] = fmt.Sprintf("refs/heads/%06d%s", i, c.suffix)
		}
		in := pktCommands(refs)
		req, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRequestBytes: int64(len(in)) + 1, Timeout: time.Hour})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		req.deadline = time.Now().Add(time.Hour)
		var ferr error
		alloc := allocOf(func() { _, _, _, ferr = req.FoldCollision() })
		if ferr != nil {
			t.Fatalf("%s: %v", c.name, ferr)
		}
		bound := c.total + foldSlackPerRef*n
		t.Logf("%-8s %d bytes in all (measured %d, bound %d)", c.name, alloc, c.total, bound)
		if alloc > bound {
			t.Errorf("%s: FoldCollision allocated %d bytes for %d refs, bound %d (%.1f per ref over the measure)", c.name, alloc, n, bound, float64(alloc-c.total)/n)
		}
	}
}

// TestFoldCollisionAllocationIsBounded: the round-3 shapes allocated up to
// 240 times the request (cases.Fold() allocated per component); the allocation
// is now a small multiple of what is charged.
func TestFoldCollisionAllocationIsBounded(t *testing.T) {
	for name, refs := range foldShapes() {
		in := pktCommands(refs)
		// Parse's own 30 s limit also expires on the slowest shape under -race on a
		// loaded machine (seen once in 20 runs): the time is not what is measured.
		req, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRequestBytes: int64(len(in)) + 1, Timeout: time.Hour})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// This test counts bytes, not seconds: Parse's own time limit would
		// otherwise expire during the slow shapes under -race and fail the call.
		req.deadline = time.Now().Add(time.Hour)
		before := req.mem.used
		var ferr error
		alloc := allocOf(func() { _, _, _, ferr = req.FoldCollision() })
		if ferr != nil {
			t.Fatalf("%s: %v", name, ferr)
		}
		if req.mem.used != before {
			t.Errorf("%s: the budget holds %d after the call, %d before", name, req.mem.used, before)
		}
		// One bound per shape, each the ratio measured on 2026-11-30 (go1.x,
		// allocation counts are exact) plus a margin of about 2 %. A single 32x
		// bound let ASCII (measured 1.035x) allocate 30x more unnoticed: a literal
		// +40 bytes per ref (+0.045x here) was GREEN. The copies the pipeline makes
		// of a ref that is not ASCII, one per step, are what separate the shapes.
		bound := int64(foldAllocBounds[name] * float64(len(in)))
		if foldAllocBounds[name] == 0 {
			t.Fatalf("%s: no allocation bound for this shape", name)
		}
		if alloc > bound {
			t.Errorf("%s: FoldCollision allocated %d bytes for a %d-byte request (bound %d, %.3fx)", name, alloc, len(in), bound, foldAllocBounds[name])
		}
		t.Logf("%-16s request %8d alloc %9d (%.1fx)", name, len(in), alloc, float64(alloc)/float64(len(in)))
	}
}

// TestFoldCollisionIsChargedBeforeItAllocates: a budget too small for the keys
// refuses the call, whatever it already holds, and allocates (almost) nothing.
func TestFoldCollisionIsChargedBeforeItAllocates(t *testing.T) {
	refs := foldShapes()["slash+U+1D160"]
	in := pktCommands(refs)
	// Parse's own default 30 s expired once under -race at load 22 (10.9 s measured
	// on this shape): the time is not what is tested.
	req, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRequestBytes: int64(len(in)) + 1, Timeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// The budget is asserted here, not the time: a deadline that expired during
	// a slow run (-race) would also be a *ProtocolError and hide a missing charge.
	req.deadline = time.Now().Add(time.Hour)
	// leave the budget 1 MiB: the keys alone need 3x the request
	req.mem.max = req.mem.used + 1<<20
	var ferr error
	alloc := allocOf(func() { _, _, _, ferr = req.FoldCollision() })
	var pe *ProtocolError
	if !errors.As(ferr, &pe) || !strings.Contains(ferr.Error(), "bytes of memory") {
		t.Fatalf("a budget of 1 MiB: %v", ferr)
	}
	// A refused call allocates nothing of its own: the tables (keys, index, 9000
	// entries, about 180 kB) are made only after the charge. 32 kB leaves room for
	// the error value and the runtime's own bookkeeping.
	if alloc > 32<<10 {
		t.Errorf("refused after allocating %d bytes", alloc)
	}
	t.Logf("refused call allocated %d bytes", alloc)
	// and the exact edge: the charge of the keys is made in one step, so the
	// first byte over refuses and the last under does not
	req.mem.used = 0
	var need int64 = folderBytes
	longest := 0
	for _, c := range req.Commands {
		need += keyFactor*int64(len(c.Ref)) + 16 + 4
		longest = max(longest, len(c.Ref))
	}
	need += 2 * keyFactor * int64(longest)
	req.mem.max = need - 1
	if _, _, _, err := req.FoldCollision(); err == nil {
		t.Error("a budget one byte short of the charge was accepted")
	}
	req.mem.max = need + 64<<20
	if _, _, _, err := req.FoldCollision(); err != nil {
		t.Errorf("a budget of the charge and more: %v", err)
	}
}

// TestFoldCollisionChargesTheCopiesOfANonASCIIRef: a ref that is not ASCII is
// charged transientFactor bytes per byte BEFORE the pipeline copies it, on top
// of the charge of the keys, and an ASCII ref is not.
func TestFoldCollisionChargesTheCopiesOfANonASCIIRef(t *testing.T) {
	charged := func(refs ...string) int64 {
		n, longest := int64(folderBytes), 0
		for _, r := range refs {
			n += keyFactor*int64(len(r)) + 16 + 4
			longest = max(longest, len(r))
		}
		return n + 2*keyFactor*int64(longest)
	}
	call := func(max int64, refs ...string) error {
		req := &Request{mem: &budget{max: max}, deadline: time.Now().Add(time.Hour)}
		for _, r := range refs {
			req.Commands = append(req.Commands, Command{Ref: r})
		}
		_, _, _, err := req.FoldCollision()
		return err
	}
	ascii := []string{"refs/heads/Alpha", "refs/heads/beta"}
	if err := call(charged(ascii...), ascii...); err != nil {
		t.Errorf("ASCII refs, exactly the charge: %v", err)
	}
	mixed := []string{"refs/heads/Alpha", "refs/heads/été"}
	need := charged(mixed...) + transientFactor*int64(len(mixed[1]))
	if err := call(need, mixed...); err != nil {
		t.Errorf("a non-ASCII ref, exactly the charge and its copies: %v", err)
	}
	var pe *ProtocolError
	if err := call(need-1, mixed...); !errors.As(err, &pe) {
		t.Errorf("a non-ASCII ref, one byte short of its copies: %v", err)
	}
}

func TestFoldCollisionHonoursTheDeadline(t *testing.T) {
	req := &Request{
		Commands: []Command{{Ref: "refs/heads/a"}, {Ref: "refs/heads/b"}},
		mem:      &budget{max: 1 << 20},
		deadline: time.Now().Add(-time.Second),
	}
	_, _, _, err := req.FoldCollision()
	var pe *ProtocolError
	if !errors.As(err, &pe) {
		t.Fatalf("a deadline in the past: %v", err)
	}
	// the deadline is Parse's own
	in := pktCommands([]string{"refs/heads/a", "refs/heads/b"})
	r, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{Timeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(r.deadline); d < 59*time.Minute || d > time.Hour {
		t.Errorf("the request's deadline is in %v", d)
	}
	r.deadline = time.Now().Add(-time.Millisecond)
	if _, _, _, err := r.FoldCollision(); err == nil {
		t.Error("an expired request deadline was ignored")
	}
}

// TestFoldCollisionRefusesAHandBuiltRequest: a Request that Parse did not make
// carries no budget and no deadline; FoldCollision used to give it a fresh
// 64 MiB and 30 s on every call. It is refused now (round 4).
func TestFoldCollisionRefusesAHandBuiltRequest(t *testing.T) {
	req := &Request{Commands: []Command{{Ref: "refs/heads/a"}, {Ref: "refs/heads/A"}}}
	_, _, ok, err := req.FoldCollision()
	var pe *ProtocolError
	if ok || !errors.As(err, &pe) {
		t.Fatalf("a request Parse did not make: ok=%v err=%v", ok, err)
	}
}

// ---- Parse: charge before work ---------------------------------------------

func TestParseChargesTheCapabilityListBeforeSplittingIt(t *testing.T) {
	cmd := ZeroID + " " + idA + " refs/heads/a"
	spaces := cmd + "\x00" + strings.Repeat(" ", pktline.MaxData-len(cmd)-2)
	in := pktCmdsRaw(t, spaces)
	for _, mem := range []int64{1, 300} {
		var err error
		alloc := allocOf(func() {
			_, err = Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: mem})
		})
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			t.Fatalf("MaxMemoryBytes=%d: %v", mem, err)
		}
		// the packet itself is read into 65 kB and copied; the Split of the
		// round-3 repro added 1.3 MiB
		if alloc > 400<<10 {
			t.Errorf("MaxMemoryBytes=%d: %d bytes allocated", mem, alloc)
		}
	}
	// accepted with room: no allocation per space either
	var err error
	alloc := allocOf(func() { _, err = Parse(pktline.NewReader(bytes.NewReader(in)), Limits{}) })
	if err != nil {
		t.Fatal(err)
	}
	if alloc > 400<<10 {
		t.Errorf("accepted: %d bytes allocated", alloc)
	}
}

func pktCmdsRaw(t *testing.T, lines ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for _, l := range lines {
		if err := w.Data([]byte(l)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestParseChargeIsExact pins the charge of one command: the line, two
// Commands (the slice doubles) and 4 bytes of index.
func TestParseChargeIsExact(t *testing.T) {
	line := ZeroID + " " + idA + " refs/heads/a"
	in := pktCmdsRaw(t, line+"\x00report-status")
	need := int64(len(line)+len("report-status")) + 2*commandBytes + 4
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: need}); err != nil {
		t.Errorf("the exact charge: %v", err)
	}
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: need - 1}); err == nil {
		t.Error("one byte under the charge was accepted")
	}
	// a second command is charged the same without the capability list
	in = pktCmdsRaw(t, line+"\x00report-status", ZeroID+" "+idA+" refs/heads/b")
	need2 := need + int64(len(line)) + 2*commandBytes + 4
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: need2}); err != nil {
		t.Errorf("two commands, the exact charge: %v", err)
	}
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: need2 - 1}); err == nil {
		t.Error("two commands, one byte under the charge was accepted")
	}
}

// TestDefaultMemoryIsFinite: the default budget does not follow MaxRequestBytes
// to infinity.
func TestDefaultMemoryIsFinite(t *testing.T) {
	for _, req := range []int64{0, 1, 8 << 20, 1 << 40, 1<<63 - 1} {
		l := Limits{MaxRequestBytes: req}.withDefaults()
		if l.MaxMemoryBytes != DefaultLimits.MaxMemoryBytes || l.MaxMemoryBytes <= 0 || l.MaxMemoryBytes > 1<<30 {
			t.Errorf("MaxRequestBytes=%d: MaxMemoryBytes=%d", req, l.MaxMemoryBytes)
		}
	}
	if l := (Limits{MaxMemoryBytes: 5}).withDefaults(); l.MaxMemoryBytes != 5 {
		t.Errorf("an explicit limit became %d", l.MaxMemoryBytes)
	}
	// a request that outgrows the default is refused, with the request limit lifted
	var refs []string
	for i := 0; i < 5000; i++ {
		refs = append(refs, fmt.Sprintf("refs/heads/%06d/%s", i, strings.Repeat("x", 900)))
	}
	in := pktCommands(refs)
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRequestBytes: 1 << 40, MaxRefNameBytes: 1000, MaxMemoryBytes: 1 << 20}); err == nil {
		t.Error("a 4.5 MB request in a 1 MiB budget")
	}
}

// ---- refs Parse accepts and WriteReport refuses ----------------------------

// TestRefNameWithACodePointOfALaterUnicodeIsRefused: FoldKey folds with the
// tables of the toolchain, so a code point they do not assign is not folded and
// could alias a protected name on a file system that knows it. CheckRefName
// fails closed, whatever toolchain built the test: U+1C89 and U+A7CB came with
// Unicode 16, and are refused exactly when unicode.Version is older.
// Under GOTOOLCHAIN=go1.26.0 (Unicode 15.0.0) they MUST be refused.
func TestRefNameWithACodePointOfALaterUnicodeIsRefused(t *testing.T) {
	major, _, _ := strings.Cut(unicode.Version, ".")
	v, err := strconv.Atoi(major)
	if err != nil {
		t.Fatalf("unicode.Version %q", unicode.Version)
	}
	for _, c := range []struct {
		r     rune
		added int
	}{{0x1c89, 16}, {0xa7cb, 16}, {0x0378, 1 << 30}, {0x10ffff, 1 << 30}, {0xe0080, 1 << 30}} {
		err := CheckRefName("refs/heads/x" + string(c.r) + "y")
		if known := v >= c.added; known && err != nil {
			t.Errorf("U+%04X is in Unicode %d and the build has %s: refused: %v", c.r, c.added, unicode.Version, err)
		} else if !known && err == nil {
			t.Errorf("U+%04X is unassigned in Unicode %s: accepted", c.r, unicode.Version)
		}
	}
	// An assigned letter, a mark, a private use and a format character stay accepted.
	for _, s := range []string{"é", "ß", "́", "", "‍", "日本"} {
		if strings.ContainsRune(s, 0x200d) {
			// default-ignorable: refused since round 6 (TestR6DefaultIgnorablesRefused)
			if CheckRefName("refs/heads/"+s) == nil {
				t.Errorf("%+q accepted", s)
			}
			continue
		}
		if err := CheckRefName("refs/heads/" + s); err != nil {
			t.Errorf("%+q refused: %v", s, err)
		}
	}
	// And through Parse.
	_, perr := Parse(pktline.NewReader(bytes.NewReader(pktCmdsRaw(t, "0000000000000000000000000000000000000000 "+strings.Repeat("1", 40)+" refs/heads/x͸y\x00report-status"))), DefaultLimits)
	if perr == nil {
		t.Errorf("Parse accepted an unassigned code point")
	}
}

func TestParseRefusesWhatWriteReportRefuses(t *testing.T) {
	for _, ref := range []string{
		"refs/heads/a\u009bb", // C1: CSI
		"refs/heads/a\u0080b",
		"refs/heads/a\u009fb",
		"refs/heads/a\xffb", // invalid UTF-8
		"refs/heads/a\xc3",  // truncated sequence
		"refs/heads/a�b",
	} {
		if err := CheckRefName(ref); err == nil {
			t.Errorf("CheckRefName accepts %+q", ref)
		}
		_, err := Parse(pktline.NewReader(bytes.NewReader(pktCommands([]string{ref}))), Limits{})
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			t.Errorf("Parse accepts %+q (%v)", ref, err)
		}
	}
	// what is neither: accepted by both
	for _, ref := range []string{"refs/heads/é", "refs/heads/日本", "refs/heads/aüb"} {
		req, err := Parse(pktline.NewReader(bytes.NewReader(pktCommands([]string{ref}))), Limits{})
		if err != nil {
			t.Errorf("%+q: %v", ref, err)
			continue
		}
		rep := &Report{Results: []RefResult{{Ref: req.Commands[0].Ref}}}
		if werr := WriteReport(&bytes.Buffer{}, req.Caps, rep); werr != nil {
			t.Errorf("%+q accepted by Parse, refused by WriteReport: %v", ref, werr)
		}
	}
}

// ---- Parse allocation, the claim of the pull request -----------------------

// TestParseAllocationOfMinimalCommands measures what the pull request says:
// the budget charges about 2.0x of the request, retained memory is about 1.6x,
// and the total allocation (garbage included: the packet reader's copy of each
// line, the string copy, the doubling slice) is within 4x (3.6x measured), not
// the 3x an earlier description of this change claimed.
func TestParseAllocationOfMinimalCommands(t *testing.T) {
	var refs []string
	for i := 0; i < 10000; i++ {
		refs = append(refs, fmt.Sprintf("refs/%x/%x", i>>8, i&255))
	}
	in := pktCommands(refs)
	var req *Request
	var err error
	alloc := allocOf(func() { req, err = Parse(pktline.NewReader(bytes.NewReader(in)), Limits{}) })
	if err != nil || len(req.Commands) != 10000 {
		t.Fatalf("%v", err)
	}
	if bound := 4 * int64(len(in)); alloc > bound {
		t.Errorf("10000 minimal commands: %d bytes allocated for %d (bound %d)", alloc, len(in), bound)
	}
	if req.mem.used > 21*int64(len(in))/10 {
		t.Errorf("charged %d for %d", req.mem.used, len(in))
	}
	t.Logf("10000 minimal commands: request %d, allocated %d (%.2fx), charged %d (%.2fx)", len(in), alloc, float64(alloc)/float64(len(in)), req.mem.used, float64(req.mem.used)/float64(len(in)))
}
