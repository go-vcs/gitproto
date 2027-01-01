package odb

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// BenchmarkReadAll reads every object of GITPROTO_BENCH_REPO, with this
// package, with this package without its delta base cache, and with `git
// cat-file --batch-all-objects --batch` (the object ids are listed first by
// `--batch-all-objects --batch-check`, outside the timers). The sides take
// turns inside each iteration, each with its own timer; the Go sides run on one
// core. Do not run it on a loaded machine -- see BENCHMARK.md.
func BenchmarkReadAll(b *testing.B) {
	repo := os.Getenv("GITPROTO_BENCH_REPO")
	if repo == "" {
		b.Skip("GITPROTO_BENCH_REPO not set")
	}
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git not installed")
	}
	gitDir := repo
	if st, err := os.Stat(filepath.Join(repo, ".git")); err == nil && st.IsDir() {
		gitDir = filepath.Join(repo, ".git")
	}
	benchReadAll(b, gitDir)
}

// BenchmarkReadDeepChains is BenchmarkReadAll on a repository it makes: 1000
// revisions of one 64 KiB file, repacked by git in chains of up to 50 deltas
// (the default depth of `git repack`) and of up to 250.
func BenchmarkReadDeepChains(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git not installed")
	}
	for _, depth := range []int{50, 250} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			gitDir := filepath.Join(b.TempDir(), "deep.git")
			git := func(stdin io.Reader, args ...string) {
				b.Helper()
				cmd := exec.Command("git", args...)
				cmd.Stdin = stdin
				if out, err := cmd.CombinedOutput(); err != nil {
					b.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git(nil, "init", "-q", "--bare", gitDir)
			git(deepHistory(1000, 1024), "--git-dir", gitDir, "fast-import", "--quiet")
			git(nil, "--git-dir", gitDir, "-c", "pack.threads=1", "repack", "-adfq", "--window=2", fmt.Sprintf("--depth=%d", depth))
			benchReadAll(b, gitDir)
		})
	}
}

// deepHistory is a fast-import stream of revs commits, each changing one line
// of a file of lines lines of 64 bytes.
func deepHistory(revs, lines int) io.Reader {
	file := make([]string, lines)
	seed := uint64(1)
	line := func() string {
		s := ""
		for len(s) < 63 {
			seed = seed*6364136223846793005 + 1442695040888963407
			s += fmt.Sprintf("%016x", seed)
		}
		return s[:63] + "\n"
	}
	for i := range file {
		file[i] = line()
	}
	var w bytes.Buffer
	for r := 0; r < revs; r++ {
		file[(r*37)%lines] = line()
		fmt.Fprintf(&w, "commit refs/heads/main\ncommitter A <a@example.com> %d +0000\ndata 1\nx\nM 100644 inline f\ndata %d\n", 1700000000+r, 64*lines)
		for _, l := range file {
			w.WriteString(l)
		}
		w.WriteString("\n")
	}
	return &w
}

func benchReadAll(b *testing.B, gitDir string) {
	listCmd := exec.Command("git", "--git-dir", gitDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(deltabase)")
	listing, err := listCmd.Output()
	if err != nil {
		b.Fatal(err)
	}
	var ids []packfile.ID
	base := map[string]string{} // a base that is not a delta has the zero id for its own
	for _, ln := range bytes.Split(bytes.TrimSpace(listing), []byte("\n")) {
		name, from, _ := bytes.Cut(ln, []byte(" "))
		id, err := packfile.ParseID(string(name))
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
		base[string(name)] = string(from)
	}
	var links, deepest int
	for name := range base {
		n := 0
		for at := base[name]; base[at] != ""; at = base[at] {
			n++
		}
		links += n
		deepest = max(deepest, n)
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	// A store is opened for each pass, inside the timer: git's process starts
	// with an empty cache every time, so this package must too.
	read := func(l Limits) (n int64) {
		s, err := Open(filepath.Join(gitDir, "objects"), l)
		if err != nil {
			b.Fatal(err)
		}
		defer s.Close()
		for _, id := range ids {
			_, d, err := s.Read(context.Background(), id, 1<<30)
			if err != nil {
				b.Fatal(err)
			}
			n += int64(len(d))
		}
		return n
	}
	sides := []func() int64{
		func() int64 { return read(Limits{}) },
		func() int64 { return read(Limits{NoDeltaCache: true}) },
		func() int64 {
			cmd := exec.Command("git", "--git-dir", gitDir, "cat-file", "--batch-all-objects", "--batch")
			out, err := cmd.StdoutPipe()
			if err != nil {
				b.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				b.Fatal(err)
			}
			n, err := io.Copy(io.Discard, out)
			if err != nil {
				b.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				b.Fatal(err)
			}
			return n
		},
		func() int64 { return read(Limits{TrustPackIndex: true}) },
	}
	took := make([]time.Duration, len(sides))
	size := make([]int64, len(sides))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for k := range sides {
			side := (i + k) % len(sides)
			t0 := time.Now()
			size[side] = sides[side]()
			took[side] += time.Since(t0)
		}
	}
	b.StopTimer()
	if size[0] != size[1] {
		b.Fatalf("%d bytes read with the cache, %d without", size[0], size[1])
	}
	per := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / float64(b.N) }
	b.ReportMetric(per(took[0]), "go-ns/op")
	b.ReportMetric(per(took[1]), "nocache-ns/op")
	b.ReportMetric(per(took[2]), "git-ns/op")
	b.ReportMetric(float64(took[0])/float64(took[2]), "ratio")
	b.ReportMetric(float64(took[1])/float64(took[2]), "nocache-ratio")
	b.ReportMetric(float64(size[0]), "go-bytes")
	b.ReportMetric(float64(size[2]), "git-bytes")
	b.ReportMetric(per(took[3]), "nohash-ns/op")
	b.ReportMetric(float64(len(ids)), "objects")
	b.ReportMetric(float64(links), "links")
	b.ReportMetric(float64(deepest), "deepest")
}
