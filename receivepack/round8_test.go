package receivepack

import (
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	r8one = "1111111111111111111111111111111111111111"
)

// documentedCumulativeBound is the bound the docs of CheckRefName, Limits and
// foldRefusal state over every length: under 64x (the worst measured, 56.9x, is
// U+16126 at 10943-10999 bytes); the name is refused only after the allocation.
const documentedCumulativeBound = 64.0

// documentedLive is the charge (transientFactor); the docs say live is MODELLED
// at about 9-13 times (liveStages gives 9; buffer growth slack and the caller's
// name make up the rest).
const documentedLive = 24.0

func r8name(pre string, r rune, n int) string {
	s := string(r)
	return pre + strings.Repeat(s, (n-len(pre))/len(s))
}

func r8cumulative(name string) float64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	_ = CheckRefName(name)
	runtime.ReadMemStats(&b)
	return float64(b.TotalAlloc-a.TotalAlloc) / float64(len(name))
}

// A FAST pin of the documented cumulative factor on the worst runes the
// (slow) sweep found, at 1024 and 16383 bytes.
func TestCheckRefNameCumulativeAllocationWithinDoc(t *testing.T) {
	for _, r := range []rune{0x16126, 0x1f82} {
		for _, n := range []int{1024, 16383} {
			for _, pre := range []string{"refs/heads/", "refs/h/"} {
				name := r8name(pre, r, n)
				_ = CheckRefName(name) // warm up
				worst := 0.0
				for i := 0; i < 3; i++ {
					worst = max(worst, r8cumulative(name))
				}
				t.Logf("U+%04X %-11s at %d bytes: %.1fx cumulative", r, pre, len(name), worst)
				if worst >= documentedCumulativeBound {
					t.Errorf("U+%04X at %d bytes: %.1fx, documented under %.0fx", r, len(name), worst, documentedCumulativeBound)
				}
			}
		}
	}
}

// A DENSE scan of the length: the factor is not monotonic (buffer growth steps),
// U+16126 reaches 53.7-56.9x at 10943-10999 bytes. Every length of that window
// is always scanned; the rest by a stride (wider under -short).
func TestCheckRefNameCumulativeAllocationDenseScan(t *testing.T) {
	stride := 211
	if testing.Short() {
		stride = 1999
	}
	worst, at := 0.0, ""
	try := func(r rune, n int) {
		name := r8name("refs/heads/", r, n)
		f := max(r8cumulative(name), r8cumulative(name))
		if f > worst {
			worst, at = f, "U+"+strings.ToUpper(strconv.FormatInt(int64(r), 16))+" len "+strconv.Itoa(len(name))
		}
	}
	for _, r := range []rune{0x16126, 0x1f82, 0x0390, 0xac01} {
		// from 256 bytes: below, the fixed cost of the folder (about 4 KiB)
		// dominates and a "factor" is meaningless (60x at 63 bytes)
		for n := 256; n <= maxCheckedRefName; n += stride {
			try(r, n)
		}
		for n := 10900; n <= 11050; n++ {
			try(r, n)
		}
	}
	t.Logf("worst cumulative factor: %.1fx (%s)", worst, at)
	if worst >= documentedCumulativeBound {
		t.Errorf("%.1fx (%s), documented under %.0fx", worst, at, documentedCumulativeBound)
	}
}

// liveStages replays the steps of folder.pipelineCGJ and returns the largest
// number of bytes held at once by one step: the input of the step, its output
// and, for a step that builds its output (strings.Map, the case folder), a
// second buffer as large as the output (the builder before the final copy).
// A heap sampler cannot say it: it counts garbage the collector has not yet
// freed (37x measured, for U+16126 at 16383 bytes, which is not live).
func liveStages(name string) float64 {
	f := newFolder()
	steps := []func(string) string{
		norm.NFD.String,
		func(s string) string {
			return strings.Map(func(r rune) rune {
				if unicode.Is(defaultIgnorable, r) {
					return -1
				}
				return r
			}, s)
		},
		f.fold.String,
		func(s string) string { return strings.Map(unicode.ToUpper, s) },
		f.fold.String,
		norm.NFD.String,
	}
	peak, s := 0, name
	for _, step := range steps {
		out := step(s)
		peak = max(peak, len(s)+2*len(out))
		s = out
	}
	return float64(peak) / float64(len(name))
}

// The live-at-once figure of the docs: the step with most bytes held (see
// liveStages) stays under transientFactor, which is what Parse charges.
func TestCheckRefNameLiveBytesWithinDoc(t *testing.T) {
	worst := 0.0
	for _, r := range []rune{0x16126, 0x1f82, 0x0390, 0xd4db, 0x1f9a} {
		for _, n := range []int{1024, 16383} {
			f := liveStages(r8name("refs/heads/", r, n))
			t.Logf("U+%04X at %d bytes: %.1fx held at the busiest step", r, n, f)
			worst = max(worst, f)
		}
	}
	if worst > documentedLive {
		t.Errorf("%.1fx held at once, documented %.0fx", worst, documentedLive)
	}
}

// A lone delete of a namespace root is refused, in any case.
func TestDeleteOfNamespaceRootIsRefused(t *testing.T) {
	for _, ref := range []string{"refs/heads", "refs/tags", "refs/HEADS", "refs/Tags", "refs/hEaDs"} {
		if _, err := r7cmd(t, r8one, ZeroID, ref); err == nil {
			t.Errorf("delete of %q accepted", ref)
		}
	}
	// other one-level deletes stay allowed, as in git
	for _, ref := range []string{"refs/stash", "refs/notes", "refs/headsx"} {
		if _, err := r7cmd(t, r8one, ZeroID, ref); err != nil {
			t.Errorf("delete of %q refused: %v", ref, err)
		}
	}
}

// git's check_or_sanitize_refname (refs.c:303) refuses a name that is exactly
// "@"; "refs/@" is that name once "refs/" is cut, as receive-pack does.
func TestDeleteOfRefsAtIsRefused(t *testing.T) {
	if _, err := r7cmd(t, r8one, ZeroID, "refs/@"); err == nil {
		t.Error("delete of refs/@ accepted")
	}
	if err := checkRefName("refs/@", true); err == nil {
		t.Error("checkRefName(refs/@, one-level) accepted")
	}
	if _, err := r7cmd(t, r8one, ZeroID, "refs/heads/@"); err != nil {
		t.Errorf("delete of refs/heads/@ refused: %v", err)
	}
}
