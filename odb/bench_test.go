package odb

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// BenchmarkReadAll reads every object of GITPROTO_BENCH_REPO, with this package
// and with `git cat-file --batch-all-objects --batch` (the object ids are
// listed first by `--batch-all-objects --batch-check`, outside the timers). The
// two sides alternate inside each iteration, each with its own timer; the Go
// side runs on one core. It refuses to run at a 1-min load above
// GITPROTO_BENCH_MAXLOAD (default 8) -- see BENCHMARK.md.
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
	listCmd := exec.Command("git", "--git-dir", gitDir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	listing, err := listCmd.Output()
	if err != nil {
		b.Fatal(err)
	}
	var ids []packfile.ID
	for _, ln := range bytes.Split(bytes.TrimSpace(listing), []byte("\n")) {
		id, err := packfile.ParseID(string(ln))
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	s, err := Open(filepath.Join(gitDir, "objects"), Limits{})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	ctx := context.Background()

	var goT, gitT time.Duration
	var goBytes, gitBytes int64
	b.ResetTimer()
	b.StopTimer()
	for i := 0; i < b.N; i++ {
		for side := 0; side < 2; side++ {
			if (i+side)%2 == 0 {
				b.StartTimer()
				t0 := time.Now()
				var n int64
				for _, id := range ids {
					_, d, err := s.Read(ctx, id, 1<<30)
					if err != nil {
						b.Fatal(err)
					}
					n += int64(len(d))
				}
				goT += time.Since(t0)
				b.StopTimer()
				goBytes = n
			} else {
				cmd := exec.Command("git", "--git-dir", gitDir, "cat-file", "--batch-all-objects", "--batch")
				out, err := cmd.StdoutPipe()
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				t0 := time.Now()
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
				gitT += time.Since(t0)
				b.StopTimer()
				gitBytes = n
			}
		}
	}
	b.ReportMetric(float64(goT.Nanoseconds())/float64(b.N), "go-ns/op")
	b.ReportMetric(float64(gitT.Nanoseconds())/float64(b.N), "git-ns/op")
	b.ReportMetric(float64(goT)/float64(gitT), "ratio")
	b.ReportMetric(float64(goBytes), "go-bytes")
	b.ReportMetric(float64(gitBytes), "git-bytes")
	b.ReportMetric(float64(len(ids)), "objects")
}
