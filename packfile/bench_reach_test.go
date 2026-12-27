package packfile

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// benchPush is a repository of 3000 commits over 2000 files (50 directories of
// 40) and a push of n commits on its head, each changing one file.
func benchPush(n int) *scenario {
	s := newScenario()
	var dirs [50][40]ID
	for d := range dirs {
		for f := range dirs[d] {
			dirs[d][f] = s.store.add(Blob, fmt.Appendf(nil, "%d/%d", d, f))
		}
	}
	var trees [50]treeRef
	subtree := func(m mapStore, d int) {
		e := map[string]treeRef{}
		for f, id := range dirs[d] {
			e[fmt.Sprintf("file%02d", f)] = file(id)
		}
		trees[d] = dir(m.tree(e))
	}
	for d := range dirs {
		subtree(s.store, d)
	}
	var head ID
	commit := func(m mapStore, i int) {
		d, f := i%50, i*7%40
		dirs[d][f] = m.add(Blob, fmt.Appendf(nil, "change %d", i))
		subtree(m, d)
		e := map[string]treeRef{}
		for k, t := range trees {
			e[fmt.Sprintf("dir%02d", k)] = t
		}
		var parents []ID
		if i > 0 {
			parents = []ID{head}
		}
		head = m.commit(m.tree(e), 1000+i, parents...)
	}
	const history = 3000
	for i := range history {
		commit(s.store, i)
	}
	s.refs["refs/heads/main"] = head
	for i := range n {
		commit(s.push, history+i)
	}
	s.tips = []Tip{{head, Commit}}
	return s
}

// TestBenchReachableAgainstGit times the two checks of this package against the
// one git 2.98 makes at the same point of a push (connected.c: git rev-list
// --objects --stdin --not --all --quiet --alternate-refs
// --connectivity-check=<mode>), and, as a whole, against git receive-pack.
// GOMAXPROCS=1, git pinned to one thread by the caller (offload bench gives one
// core), interleaved rounds in alternating order (ABBA). Run with
// GITPROTO_BENCH=1 and GITPROTO_GIT298 on a quiet machine.
func TestBenchReachableAgainstGit(t *testing.T) {
	if os.Getenv("GITPROTO_BENCH") != "1" {
		t.Skip("set GITPROTO_BENCH=1 (and mind the load)")
	}
	git := gitOracle(t)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	ctx := context.Background()
	rounds := 14
	for _, n := range []int{1, 10, 100} {
		s := benchPush(n)
		pack := s.pack()

		// git's repository: the history in one pack, the refs packed.
		base := t.TempDir()
		gitCmd(t, base, nil, "init", "-q", "--bare", ".")
		for id, o := range s.store {
			writeLoose(t, base, id, o.t, o.b)
		}
		writeFile(t, filepath.Join(base, "packed-refs"), fmt.Appendf(nil, "%s refs/heads/main\n", s.refs["refs/heads/main"]))
		var all bytes.Buffer
		for id := range maps.Keys(s.store) {
			fmt.Fprintf(&all, "%s\n", id)
		}
		gitCmd(t, base, all.Bytes(), "pack-objects", "-q", filepath.Join(base, "objects", "pack", "pack"))
		gitCmd(t, base, nil, "prune-packed", "-q")
		// checkRepo also holds the pushed objects, as the quarantine does.
		checkRepo := t.TempDir()
		if err := os.CopyFS(checkRepo, os.DirFS(base)); err != nil {
			t.Fatal(err)
		}
		for id, o := range s.push {
			writeLoose(t, checkRepo, id, o.t, o.b)
		}

		env := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		revList := func(mode string) func() time.Duration {
			return func() time.Duration {
				cmd := exec.Command(git, "-C", checkRepo, "rev-list", "--objects", "--stdin", "--not", "--all",
					"--alternate-refs", "--quiet", "--connectivity-check="+mode)
				cmd.Env = env
				cmd.Stdin = bytes.NewReader([]byte(s.tips[0].ID.String() + "\n"))
				t0 := time.Now()
				out, err := cmd.CombinedOutput()
				d := time.Since(t0)
				if err != nil || len(out) != 0 {
					t.Fatalf("%v %s", err, out)
				}
				return d
			}
		}
		var push bytes.Buffer
		push.WriteString(pkt(fmt.Sprintf("%s %s refs/heads/main\x00report-status", s.refs["refs/heads/main"], s.tips[0].ID)))
		push.WriteString("0000")
		push.Write(pack)
		receive := func(mode string) func() time.Duration {
			return func() time.Duration {
				d := t.TempDir()
				defer os.RemoveAll(d)
				if err := os.CopyFS(d, os.DirFS(base)); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(git, "-c", "transfer.connectivityCheck="+mode, "-c", "receive.autogc=false",
					"-c", "pack.threads=1", "receive-pack", d)
				cmd.Env = env
				cmd.Stdin = bytes.NewReader(push.Bytes())
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, io.Discard
				t0 := time.Now()
				err := cmd.Run()
				took := time.Since(t0)
				if err != nil || !bytes.Contains(out.Bytes(), []byte("ok refs/heads/main")) {
					t.Fatalf("%v %s", err, out.Bytes())
				}
				return took
			}
		}

		res, err := Index(ctx, bytes.NewReader(pack), t.TempDir(), s.store, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		refs := s.refValues()
		existing := func() {
			if err := CheckConnectivity(ctx, res, s.store, s.tips); err != nil {
				t.Fatal(err)
			}
		}
		reach := func(mode ReachMode) func() {
			return func() {
				rep, err := CheckReachable(ctx, res, s.store, refs, s.tips, ReachOptions{Mode: mode})
				if err != nil || rep.NewCommits != n {
					t.Fatalf("%+v %v", rep, err)
				}
			}
		}
		timed := func(f func()) func() time.Duration {
			return func() time.Duration {
				t0 := time.Now()
				f()
				return time.Since(t0)
			}
		}
		whole := func(mode ReachMode) func() time.Duration {
			check := reach(mode)
			return func() time.Duration {
				d := t.TempDir()
				defer os.RemoveAll(d)
				t0 := time.Now()
				r, err := Index(ctx, bytes.NewReader(pack), d, s.store, Limits{})
				if err != nil {
					t.Fatal(err)
				}
				took := time.Since(t0)
				t1 := time.Now()
				check()
				_ = r
				return took + time.Since(t1)
			}
		}
		subjects := []struct {
			name string
			run  func() time.Duration
		}{
			{"gitproto CheckConnectivity (links only)", timed(existing)},
			{"gitproto CheckReachable full", timed(reach(ReachFull))},
			{"gitproto CheckReachable incremental", timed(reach(ReachIncremental))},
			{"git rev-list full", revList("full")},
			{"git rev-list incremental", revList("incremental")},
			{"git rev-list auto", revList("auto")},
			{"gitproto Index + full", whole(ReachFull)},
			{"gitproto Index + incremental", whole(ReachIncremental)},
			{"git receive-pack full", receive("full")},
			{"git receive-pack incremental", receive("incremental")},
			{"git receive-pack auto", receive("auto")},
		}
		times := make([][]time.Duration, len(subjects))
		for r := range rounds {
			for k := range subjects {
				if r%2 == 1 {
					k = len(subjects) - 1 - k
				}
				times[k] = append(times[k], subjects[k].run())
			}
		}
		for k, sub := range subjects {
			t.Logf("BENCH | %d new commits | %s | %v |", n, sub.name, median(times[k]))
		}
		for _, sub := range []struct {
			name string
			f    func()
		}{{"CheckConnectivity", existing}, {"full", reach(ReachFull)}, {"incremental", reach(ReachIncremental)}} {
			var a, b runtime.MemStats
			runtime.ReadMemStats(&a)
			allocs := testing.AllocsPerRun(5, sub.f)
			runtime.ReadMemStats(&b)
			t.Logf("BENCH allocs | %d new commits | %s | %s allocs | %d bytes |", n, sub.name,
				strconv.FormatFloat(allocs, 'f', 0, 64), (b.TotalAlloc-a.TotalAlloc)/6)
		}
	}
}
