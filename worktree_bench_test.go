// SPDX-License-Identifier: BSD-3-Clause

package gitproto_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

// BenchmarkWorktreeVsGitStatus measures CheckWorktree against `git status` on the
// same clean tree. Each round runs both, alternating which goes first, and the
// two times are reported as separate metrics (ns/op is the sum). Run it with
// -cpu 1 on a quiet machine; git is told not to use threads or fsmonitor and not
// to take the index lock, so that both only read.
func BenchmarkWorktreeVsGitStatus(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git not installed")
	}
	const dirs, perDir = 100, 50 // 5000 tracked files
	dir := b.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	for d := 0; d < dirs; d++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%03d", d))
		if err := os.Mkdir(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := 0; f < perDir; f++ {
			body := fmt.Appendf(nil, "file %d/%d\n%s", d, f, make([]byte, 2048))
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%03d.txt", f)), body, 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	run("add", "-A")
	run("-c", "user.name=b", "-c", "user.email=b@example.invalid", "commit", "-q", "-m", "c")

	r, err := repo.Open(filepath.Join(dir, ".git"), repo.Options{WorkTree: dir, SkipOwnership: true})
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()

	ours := func() time.Duration {
		t0 := time.Now()
		st, err := gitproto.CheckWorktree(context.Background(), r, gitproto.WorktreeOptions{})
		d := time.Since(t0)
		if err != nil || !st.Clean() {
			b.Fatalf("%v %+v", err, st)
		}
		return d
	}
	theirs := func() time.Duration {
		cmd := exec.Command("git", "-C", dir, "-c", "core.preloadindex=false", "-c", "core.fsmonitor=false",
			"status", "--porcelain", "--untracked-files=all")
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		t0 := time.Now()
		out, err := cmd.Output()
		d := time.Since(t0)
		if err != nil || len(out) != 0 {
			b.Fatalf("%v %q", err, out)
		}
		return d
	}
	ours()
	theirs() // warm the page cache for both
	var sumOurs, sumTheirs time.Duration
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			sumOurs += ours()
			sumTheirs += theirs()
		} else {
			sumTheirs += theirs()
			sumOurs += ours()
		}
	}
	b.ReportMetric(float64(sumOurs.Nanoseconds())/float64(b.N), "gitproto-ns/op")
	b.ReportMetric(float64(sumTheirs.Nanoseconds())/float64(b.N), "git-ns/op")
}
