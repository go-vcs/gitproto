package gitproto_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
)

// benchLoadAverages reads the 1- and 5-minute load from /proc/loadavg, else from
// `uptime` ("load averages: 1.2 3.4 5.6" or "load average: 1.2, 3.4, 5.6").
func benchLoadAverages() (one, five float64, err error) {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) >= 2 {
			if one, err = strconv.ParseFloat(f[0], 64); err != nil {
				return 0, 0, err
			}
			five, err = strconv.ParseFloat(f[1], 64)
			return one, five, err
		}
	}
	out, err := exec.Command("uptime").Output()
	if err != nil {
		return 0, 0, err
	}
	s := string(out)
	i := strings.Index(s, "load average")
	if i < 0 {
		return 0, 0, fmt.Errorf("no load average in %q", s)
	}
	f := strings.Fields(strings.NewReplacer(",", " ", ":", " ").Replace(s[i+len("load average"):]))
	if len(f) > 0 && f[0] == "s" {
		f = f[1:]
	}
	if len(f) < 2 {
		return 0, 0, fmt.Errorf("short load average in %q", s)
	}
	if one, err = strconv.ParseFloat(f[0], 64); err != nil {
		return 0, 0, err
	}
	five, err = strconv.ParseFloat(f[1], 64)
	return one, five, err
}

// benchTips returns the distinct object ids the refs of dir name.
func benchTips(t testing.TB, dir string) []string {
	t.Helper()
	seen := map[string]bool{}
	var tips []string
	for _, id := range strings.Fields(gitIn(t, dir, "for-each-ref", "--format=%(objectname)")) {
		if !seen[id] {
			seen[id] = true
			tips = append(tips, id)
		}
	}
	if len(tips) == 0 {
		t.Fatal("the benchmark repository has no ref")
	}
	return tips
}

func benchMedian(d []time.Duration) time.Duration {
	c := append([]time.Duration(nil), d...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2]
}

// TestBenchNativePackAgainstGit times GitRepo.WritePack's native writer against
// `git pack-objects --revs --stdout --quiet --threads=1` (the reference) on the
// repository named by GITPROTO_BENCH_REPO, GOMAXPROCS=1, in ABBA rounds
// (native, git, git, native; the two native slots are the A/A control), only
// while both the 1- and the 5-minute load are at most GITPROTO_BENCH_MAXLOAD
// (default 8; a round that finds more waits GITPROTO_BENCH_WAIT seconds, then is
// skipped and counted). Run with GITPROTO_BENCH=1; see BENCHMARK.md.
func TestBenchNativePackAgainstGit(t *testing.T) {
	if os.Getenv("GITPROTO_BENCH") != "1" {
		t.Skip("set GITPROTO_BENCH=1 and GITPROTO_BENCH_REPO (and mind the load)")
	}
	dir := os.Getenv("GITPROTO_BENCH_REPO")
	if dir == "" {
		t.Skip("set GITPROTO_BENCH_REPO to a repository to benchmark against")
	}
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	gitDir := strings.TrimSpace(gitIn(t, dir, "rev-parse", "--absolute-git-dir"))
	// A clone wants every ref: a stored delta whose base only another branch
	// reaches would otherwise be inflated again, where git searches a new delta.
	tips := benchTips(t, dir)
	tip := strings.Join(tips, "\n")
	// No git binary configured: the native pack is served whatever its reuse
	// ratio, so the measure is the native writer and never a fallback.
	native := &gitproto.GitRepo{Dir: gitDir, Git: noGit(t)}
	req := gitproto.PackRequest{Wants: tips, OfsDelta: true}

	maxLoad := 8.0
	if v, err := strconv.ParseFloat(os.Getenv("GITPROTO_BENCH_MAXLOAD"), 64); err == nil {
		maxLoad = v
	}
	wait, _ := strconv.Atoi(os.Getenv("GITPROTO_BENCH_WAIT"))

	var nativeBytes, gitBytes, bmBytes int
	runNative := func() time.Duration {
		var o countingDiscard
		t0 := time.Now()
		if err := native.WritePack(context.Background(), req, &o); err != nil {
			t.Fatal(err)
		}
		d := time.Since(t0)
		nativeBytes = o.n
		return d
	}
	// bitmaps false: git walks the graph, as the native writer does (the
	// comparison that matters); true: git answers from a .bitmap if the
	// repository has one, without walking.
	runGit := func(bitmaps bool) time.Duration {
		var o countingDiscard
		args := []string{"-c", "pack.threads=1", "-c", "pack.useBitmaps=" + strconv.FormatBool(bitmaps)}
		if os.Getenv("GITPROTO_BENCH_NOGRAPH") != "" {
			// git without its commit-graph, to price what the graph saves it.
			args = append(args, "-c", "core.commitGraph=false")
		}
		args = append(args, "pack-objects", "--revs", "--stdout", "--quiet", "--threads=1", "--delta-base-offset")
		c := exec.Command("git", args...)
		c.Dir = gitDir
		c.Stdin = strings.NewReader(tip + "\n")
		c.Stdout = &o
		t0 := time.Now()
		if err := c.Run(); err != nil {
			t.Fatal(err)
		}
		d := time.Since(t0)
		if bitmaps {
			bmBytes = o.n
		} else {
			gitBytes = o.n
		}
		return d
	}

	const rounds = 7
	var ours, ours2, theirs, bitmap []time.Duration
	skipped := 0
	for r := 0; r < rounds; r++ {
		one, five, err := benchLoadAverages()
		for w := wait; err == nil && (one > maxLoad || five > maxLoad) && w > 0; w -= 5 {
			time.Sleep(5 * time.Second)
			one, five, err = benchLoadAverages()
		}
		if err != nil {
			t.Fatal(err)
		}
		if one > maxLoad || five > maxLoad {
			skipped++
			continue
		}
		a := runNative()
		g1 := runGit(false)
		b1 := runGit(true)
		b2 := runGit(true)
		g2 := runGit(false)
		a2 := runNative()
		ours = append(ours, a)
		ours2 = append(ours2, a2)
		theirs = append(theirs, g1, g2)
		bitmap = append(bitmap, b1, b2)
	}
	if len(ours) == 0 {
		t.Logf("BENCH native pack: DEFERRED, load above %v in all %d rounds", maxLoad, rounds)
		return
	}
	t.Logf("BENCH A/A: first-slot median %v, last-slot median %v", benchMedian(ours), benchMedian(ours2))
	ours = append(ours, ours2...)
	o, g := benchMedian(ours), benchMedian(theirs)
	t.Logf("BENCH | native %v (%d bytes) | git pack-objects %v (%d bytes) | ratio %.2f | rounds %d, skipped %d |",
		o, nativeBytes, g, gitBytes, float64(o)/float64(g), len(theirs)/2, skipped)
	if bm := benchMedian(bitmap); bmBytes != gitBytes {
		t.Logf("BENCH | native %v | git pack-objects with bitmaps %v (%d bytes) | ratio %.2f |", o, bm, bmBytes, float64(o)/float64(bm))
	} else {
		t.Logf("BENCH | native %v | git pack-objects with bitmaps (same bytes, or no bitmap in the repository) %v | ratio %.2f |", o, bm, float64(o)/float64(bm))
	}
}

// gitIn runs git in dir and returns its stdout.
func gitIn(t testing.TB, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	var out bytes.Buffer
	c.Stdout = &out
	if err := c.Run(); err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out.String()
}
