package packfile

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// loadAverages reads `uptime` ("load averages: 1.2 3.4 5.6" or "load average:
// 1.2, 3.4, 5.6"): the 1-minute and 5-minute figures.
func loadAverages() (one, five float64, err error) {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(b))
		if len(f) >= 2 {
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
	return parseUptime(string(out))
}

// parseUptime reads the load figures out of `uptime`'s text.
func parseUptime(s string) (one, five float64, err error) {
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

func TestParseUptime(t *testing.T) {
	for _, c := range []struct {
		in        string
		one, five float64
		bad       bool
	}{
		{"23:41  up 3 days,  2 users,  load averages: 1.25 3.50 5.75", 1.25, 3.5, false},
		{"up 1 day, load average: 0.5, 0.75, 1.0", 0.5, 0.75, false},
		{"no figures here", 0, 0, true},
		{"load average: 1.0", 0, 0, true},
		{"load average: x, y", 0, 0, true},
		{"load average: 1.0, y", 0, 0, true},
	} {
		one, five, err := parseUptime(c.in)
		if (err != nil) != c.bad || (!c.bad && (one != c.one || five != c.five)) {
			t.Errorf("%q: %v %v %v", c.in, one, five, err)
		}
	}
}

func TestLoadAveragesParse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has neither /proc/loadavg nor uptime")
	}
	one, five, err := loadAverages()
	if err != nil || one < 0 || five < 0 {
		t.Fatalf("%v %v %v", one, five, err)
	}
}

// TestBenchAgainstGit times Index against `git index-pack --stdin --strict
// --fix-thin` on the same pack, GOMAXPROCS=1 and pack.threads=1, in
// interleaved rounds, and only while both the 1- and the 5-minute load are at
// most 8 (a round that finds more is skipped and counted). Run with
// GITPROTO_BENCH=1; the table is printed for BENCHMARK.md.
func TestBenchAgainstGit(t *testing.T) {
	if os.Getenv("GITPROTO_BENCH") != "1" {
		t.Skip("set GITPROTO_BENCH=1 (and mind the load)")
	}
	needGit(t)
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	repo := makeRepo(t, 200)
	big := map[string][]string{
		"200 commits, deltas":                 {"pack-objects", "--stdout", "--revs", "--window=50", "--depth=50", "--delta-base-offset"},
		"200 commits, no deltas (--window=0)": {"pack-objects", "--stdout", "--revs", "--window=0"},
	}
	const rounds = 7
	for name, args := range big {
		pack := gitCmd(t, repo, []byte("HEAD\nv1\n"), args...)
		var ours, ours2, theirs []time.Duration
		skipped := 0
		runOurs := func() time.Duration {
			dir := t.TempDir()
			t0 := time.Now()
			if _, err := Index(t.Context(), bytes.NewReader(pack), dir, nil, Limits{}); err != nil {
				t.Fatal(err)
			}
			return time.Since(t0)
		}
		runGit := func() time.Duration {
			gdir := t.TempDir()
			gitCmd(t, gdir, nil, "init", "-q", "--bare")
			cmd := exec.Command("git", "-c", "pack.threads=1", "index-pack", "--stdin", "--strict", "--fix-thin")
			cmd.Dir = gdir
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
			cmd.Stdin = bytes.NewReader(pack)
			t1 := time.Now()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			return time.Since(t1)
		}
		maxLoad := 8.0
		if s := os.Getenv("GITPROTO_BENCH_MAXLOAD"); s != "" {
			if v, err := strconv.ParseFloat(s, 64); err == nil {
				maxLoad = v
			}
		}
		for r := 0; r < rounds; r++ {
			one, five, err := loadAverages()
			// Wait for the load to drop (GITPROTO_BENCH_WAIT seconds in all).
			for w := benchWait(); err == nil && (one > maxLoad || five > maxLoad) && w > 0; w -= 5 {
				time.Sleep(5 * time.Second)
				one, five, err = loadAverages()
			}
			if err != nil {
				t.Fatal(err)
			}
			if one > maxLoad || five > maxLoad {
				skipped++
				continue
			}
			// ABBA: ours, git, git, ours; the A/A pair is the two ours.
			a := runOurs()
			g1 := runGit()
			g2 := runGit()
			a2 := runOurs()
			ours = append(ours, a)
			ours2 = append(ours2, a2)
			theirs = append(theirs, g1, g2)
		}
		if len(ours) > 0 {
			t.Logf("BENCH A/A %s: first-slot median %v, last-slot median %v", name, median(ours), median(ours2))
			ours = append(ours, ours2...)
		}
		if len(ours) == 0 {
			t.Logf("BENCH %s: DEFERRED, load above 8 in all %d rounds", name, rounds)
			continue
		}
		o, g := median(ours), median(theirs)
		t.Logf("BENCH | %s | %d bytes | ours %v | git index-pack %v | ratio %.2f | rounds %d, skipped %d |",
			name, len(pack), o, g, float64(o)/float64(g), len(ours), skipped)
	}
	_ = filepath.Join
}

func benchWait() int {
	n, _ := strconv.Atoi(os.Getenv("GITPROTO_BENCH_WAIT"))
	return n
}

func median(d []time.Duration) time.Duration {
	c := append([]time.Duration(nil), d...)
	for i := range c {
		for j := i + 1; j < len(c); j++ {
			if c[j] < c[i] {
				c[i], c[j] = c[j], c[i]
			}
		}
	}
	return c[len(c)/2]
}
