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
	"testing"
	"time"
)

// timedSync adds up the time spent in Sync; with skip it does not sync at all,
// which only a measurement may do.
type timedSync struct {
	packFile
	spent *time.Duration
	skip  bool
}

func (f timedSync) Sync() error {
	if f.skip {
		return nil
	}
	t0 := time.Now()
	err := f.packFile.Sync()
	*f.spent += time.Since(t0)
	return err
}

// TestBenchIndexPhases splits the time of Index on a small push (go-vcs/gitproto#68)
// into the syncs, the garbage collector and the rest, next to git receive-pack
// forced each way: into loose objects, which it does not sync by default, and
// into a pack, which it does sync, as Index does. Left alone, git writes loose
// objects under receive.unpackLimit (100 objects) and a pack from there on.
// Each subject is there twice: the distance between the two copies is what the
// machine alone makes. Interleaved rounds in alternating order. Run with
// GITPROTO_BENCH=1 and GITPROTO_GIT298.
func TestBenchIndexPhases(t *testing.T) {
	if os.Getenv("GITPROTO_BENCH") != "1" {
		t.Skip("set GITPROTO_BENCH=1 (and mind the load)")
	}
	git := gitOracle(t)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	old := openTemp
	defer func() { openTemp = old }()
	ctx := context.Background()
	const rounds = 14
	type sample struct{ took, sync, gc time.Duration }
	for _, n := range []int{1, 10, 100} {
		s := benchPush(n)
		pack := s.pack()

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

		var push bytes.Buffer
		push.WriteString(pkt(fmt.Sprintf("%s %s refs/heads/main\x00report-status", s.refs["refs/heads/main"], s.tips[0].ID)))
		push.WriteString("0000")
		push.Write(pack)
		env := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		receive := func(limit string) func() sample {
			return func() sample {
				d := t.TempDir()
				defer os.RemoveAll(d)
				if err := os.CopyFS(d, os.DirFS(base)); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(git, "-c", "transfer.connectivityCheck=incremental", "-c", "receive.autogc=false",
					"-c", "pack.threads=1", "-c", "receive.unpackLimit="+limit, "receive-pack", d)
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
				return sample{took: took}
			}
		}
		// settle collects before the clock starts, so a run does not pay for the
		// garbage of the one before it.
		index := func(skip, settle bool) func() sample {
			return func() sample {
				d := t.TempDir()
				defer os.RemoveAll(d)
				var spent time.Duration
				openTemp = func(dir, pattern string) (packFile, error) {
					f, err := old(dir, pattern)
					if err != nil {
						return nil, err
					}
					return timedSync{f, &spent, skip}, nil
				}
				if settle {
					runtime.GC()
				}
				var a, b runtime.MemStats
				runtime.ReadMemStats(&a)
				t0 := time.Now()
				_, err := Index(ctx, bytes.NewReader(pack), d, s.store, Limits{})
				took := time.Since(t0)
				runtime.ReadMemStats(&b)
				openTemp = old
				if err != nil {
					t.Fatal(err)
				}
				return sample{took, spent, time.Duration(b.NumGC - a.NumGC)}
			}
		}
		subjects := []struct {
			name string
			run  func() sample
		}{
			{"Index A", index(false, false)},
			{"Index B", index(false, false)},
			{"Index, collected first A", index(false, true)},
			{"Index, collected first B", index(false, true)},
			{"Index without sync, collected first A", index(true, true)},
			{"Index without sync, collected first B", index(true, true)},
			{"git receive-pack, loose objects A", receive("100000")},
			{"git receive-pack, loose objects B", receive("100000")},
			{"git receive-pack, pack A", receive("1")},
			{"git receive-pack, pack B", receive("1")},
		}
		took := make([][]time.Duration, len(subjects))
		sync := make([][]time.Duration, len(subjects))
		gcs := make([]int, len(subjects))
		for r := range rounds {
			for k := range subjects {
				if r%2 == 1 {
					k = len(subjects) - 1 - k
				}
				v := subjects[k].run()
				took[k] = append(took[k], v.took)
				sync[k] = append(sync[k], v.sync)
				gcs[k] += int(v.gc)
			}
		}
		t.Logf("BENCH | %d new commits | pack of %d bytes, %d objects |", n, len(pack), len(s.push))
		for k, sub := range subjects {
			t.Logf("BENCH | %d new commits | %s | total %v | in Sync %v | %d collections in %d runs |",
				n, sub.name, median(took[k]), median(sync[k]), gcs[k], rounds)
		}
	}
}
