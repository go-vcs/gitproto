//go:build unix

package gitproto_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/repo"
)

func within(t *testing.T, d time.Duration, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("%s: still waiting after %v", what, d)
		return nil
	}
}

// The native path's own git process (the cat-file that peels a loose ref
// outside refs/heads/) runs under GitTimeout: git waits on a FIFO planted at
// objects/info/alternates before Open, and Refs answers by the deadline.
func TestPeelProcessIsBoundedByGitTimeout(t *testing.T) {
	f := newFixture(t)
	git(t, f.Bare, "update-ref", "refs/tags/loosetag", f.Tag) // an annotated tag, loose
	if err := unix.Mkfifo(filepath.Join(f.Bare, "objects", "info", "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(f.Bare, repo.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	g := gitproto.NewGitRepo(r)
	g.GitTimeout = 500 * time.Millisecond
	err = within(t, 60*time.Second, "Refs with a FIFO alternates", func() error {
		_, err := g.Refs(context.Background())
		return err
	})
	if err == nil {
		t.Error("Refs answered with the peel unanswered")
	}
}

// The deadline kills the whole process tree: a stand-in git starts a sleeping
// child that holds the output pipes; Refs returns by the deadline and the child
// is gone.
func TestDeadlineKillsTheProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	fake := filepath.Join(dir, "fakegit")
	script := "#!/bin/sh\nsleep 120 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	// On a loaded host the deadline can fire before the shell has forked its
	// child; that run proves nothing about the kill, so it is retried with a
	// deadline twice as long (the stand-in writes the pid file only once its
	// child exists).
	var pid int
	for timeout := 500 * time.Millisecond; ; timeout *= 2 {
		_ = os.Remove(pidFile)
		g := &gitproto.GitRepo{Dir: f.Bare, Git: fake, NoNativeRefs: true, GitTimeout: timeout}
		err := within(t, 60*time.Second, "Refs with a forking git", func() error {
			_, err := g.Refs(context.Background())
			return err
		})
		if err == nil {
			t.Error("Refs answered from a git that never answers")
		}
		b, rerr := os.ReadFile(pidFile)
		if rerr == nil {
			p, perr := strconv.Atoi(strings.TrimSpace(string(b)))
			if perr == nil {
				pid = p
				break
			}
		}
		if timeout >= 8*time.Second {
			t.Fatalf("the stand-in did not start its child within %v: %v", timeout, rerr)
		}
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	for i := 0; ; i++ {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			break
		}
		if i >= 200 {
			t.Fatalf("child %d survived the deadline", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A config naming a promisor remote, and a ref naming an absent object, must
// not make a listing run the command the config names (a lazy fetch).
func TestNoLazyFetchDuringListing(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(t.TempDir(), "marker")
	git(t, f.Bare, "config", "core.repositoryformatversion", "1")
	git(t, f.Bare, "config", "extensions.partialclone", "origin")
	git(t, f.Bare, "config", "remote.origin.url", f.Work)
	git(t, f.Bare, "config", "remote.origin.promisor", "true")
	git(t, f.Bare, "config", "remote.origin.uploadpack", "touch "+marker+" #")
	write(t, filepath.Join(f.Bare, "refs", "heads", "ghost"), strings.Repeat("deadbeef", 5)+"\n")

	// Control: plain git, same listing, no GIT_NO_LAZY_FETCH, does run it.
	c := exec.Command("git", "for-each-ref", "--format=%(*objecttype)")
	c.Env = append(os.Environ(), "GIT_DIR="+f.Bare, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_NO_LAZY_FETCH=0")
	_ = c.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Skip("this git does not lazy-fetch for the listing; nothing to guard")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	g := &gitproto.GitRepo{Dir: f.Bare, NoNativeRefs: true, GitTimeout: 20 * time.Second}
	// The configuration check refuses this repository before git starts; CommonCommits
	// reaches it without the goroutine Refs uses, so a missing refusal fails here
	// by assertion rather than by crashing the test binary.
	var err error
	noPanic(t, "CommonCommits", func() { _, err = g.CommonCommits(context.Background(), []string{oneID}) })
	if !errors.Is(err, gitproto.ErrConfigRefused) {
		t.Errorf("CommonCommits: %v, want ErrConfigRefused", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the listing ran the command the config names")
	}
}

// A non-directory refs/bisect in the common directory that is not even a
// regular file (a FIFO) is neither opened nor hides the worktree's refs.
func TestSharedFIFODoesNotHideWorktreeDirectory(t *testing.T) {
	f := newFixture(t)
	wtPath := filepath.Join(t.TempDir(), "wt")
	git(t, f.Work, "worktree", "add", "-q", "-b", "wtbranch", wtPath, "topic")
	git(t, wtPath, "update-ref", "refs/bisect/bad", f.Main)
	if err := unix.Mkfifo(filepath.Join(f.Work, ".git", "refs", "bisect"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(git(t, wtPath, "rev-parse", "--absolute-git-dir"), repo.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var got []gitproto.Ref
	err = within(t, 30*time.Second, "Refs with a FIFO refs/bisect", func() error {
		var err error
		got, err = gitproto.NewGitRepo(r).Refs(context.Background())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, x := range got {
		if x.Name == "refs/bisect" {
			t.Errorf("the FIFO is listed as a ref")
		}
		seen = seen || x.Name == "refs/bisect/bad"
	}
	if !seen {
		t.Errorf("refs/bisect/bad hidden by the FIFO: %+v", got)
	}
}
