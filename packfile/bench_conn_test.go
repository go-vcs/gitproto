package packfile

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBenchConnectivityAgainstGit times CheckConnectivity against the check git
// makes at the same point of a push, `git rev-list --objects --quiet <tip> --not
// --all` (connected.c, check_connected), on the same objects: the pack is
// already indexed on both sides and only the connectivity step is timed.
// GOMAXPROCS=1, interleaved rounds (ABBA), a round skipped while the 1- or
// 5-minute load is above GITPROTO_BENCH_MAXLOAD (default 8). Run with
// GITPROTO_BENCH=1. git's figure includes starting the process, which git
// itself pays at this point of a push; ours is an in-process call.
func TestBenchConnectivityAgainstGit(t *testing.T) {
	if os.Getenv("GITPROTO_BENCH") != "1" {
		t.Skip("set GITPROTO_BENCH=1 (and mind the load)")
	}
	needGit(t)
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	src := makeRepo(t, 200)
	pack := gitCmd(t, src, []byte("HEAD\nv1\n"), "pack-objects", "--stdout", "--revs", "--window=50", "--depth=50", "--delta-base-offset")
	tip := mustIDFromHex(t, string(gitCmd(t, src, nil, "rev-parse", "HEAD")))
	tips := []Tip{{ID: tip, Want: Commit}}

	// git's side: an empty repository holding the pack.
	recv := filepath.Join(t.TempDir(), "recv.git")
	gitCmd(t, "", nil, "init", "-q", "--bare", recv)
	gitCmd(t, recv, pack, "index-pack", "--stdin", "--fix-thin")
	// Ours: the same pack, indexed.
	res, err := Index(t.Context(), bytes.NewReader(pack), t.TempDir(), nil, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	runOurs := func() time.Duration {
		t0 := time.Now()
		if err := CheckConnectivity(t.Context(), res, nil, tips); err != nil {
			t.Fatal(err)
		}
		return time.Since(t0)
	}
	runGit := func() time.Duration {
		cmd := exec.Command("git", "rev-list", "--objects", "--quiet", tip.String(), "--not", "--all")
		cmd.Dir = recv
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		t0 := time.Now()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return time.Since(t0)
	}
	maxLoad := 8.0
	if s := os.Getenv("GITPROTO_BENCH_MAXLOAD"); s != "" {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			maxLoad = v
		}
	}
	const rounds = 14
	var ours, ours2, theirs []time.Duration
	skipped := 0
	for r := 0; r < rounds; r++ {
		one, five, err := loadAverages()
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
		a := runOurs()
		g1 := runGit()
		g2 := runGit()
		a2 := runOurs()
		ours = append(ours, a)
		ours2 = append(ours2, a2)
		theirs = append(theirs, g1, g2)
	}
	if len(ours) == 0 {
		t.Logf("BENCH connectivity: DEFERRED, load above %v in all %d rounds", maxLoad, rounds)
		return
	}
	t.Logf("BENCH A/A connectivity: first-slot median %v, last-slot median %v", median(ours), median(ours2))
	ours = append(ours, ours2...)
	o, g := median(ours), median(theirs)
	t.Logf("BENCH | connectivity, 200 commits | %d bytes, %d objects, %d links | ours %v | git rev-list %v | ratio %.3f | rounds %d, skipped %d |",
		len(pack), res.Objects, len(res.Links), o, g, float64(o)/float64(g), len(ours), skipped)
}

func mustIDFromHex(t *testing.T, s string) ID {
	t.Helper()
	id, err := ParseID(strings.TrimSpace(s))
	if err != nil {
		t.Fatal(err)
	}
	return id
}
