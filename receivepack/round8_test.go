package receivepack

import (
	"runtime"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	r8one = "1111111111111111111111111111111111111111"
)

// documentedCumulative is the factor the docs of CheckRefName, Limits and
// foldRefusal state ("about 49 times"). The worst measured is 48.9x (U+16126 at
// 16383 bytes); the name is refused, but only after the allocation.
const documentedCumulative = 49.5 // "about 49": 48.9 measured, rounded up half a unit

// documentedLive is the live-at-once bound the docs state (about 9 times
// measured, charged as transientFactor = 24).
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
				if worst > documentedCumulative {
					t.Errorf("U+%04X at %d bytes: %.1fx, documented about %.0fx", r, len(name), worst, documentedCumulative)
				}
			}
		}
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
