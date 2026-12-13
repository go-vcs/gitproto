//go:build unix

package gitproto

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Cancel after the leader was reaped must signal no group: the pid may belong to
// someone else by then. (exec's context watcher can run Cancel just after Wait.)
func TestCancelAfterReapSignalsNoGroup(t *testing.T) {
	var calls atomic.Int32
	old := killGroupFn
	killGroupFn = func(int) error { calls.Add(1); return nil }
	defer func() { killGroupFn = old }()

	c := exec.CommandContext(context.Background(), "true")
	ownProcessGroup(c)
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Cancel after Wait: %v, want os.ErrProcessDone", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("Cancel after the leader was reaped signalled a group %d time(s)", n)
	}
}

// Cancel on a live leader signals its group (by the leader's pid) and the
// process dies; the stopped leader is not left behind.
func TestCancelOnLiveLeaderKillsTheGroup(t *testing.T) {
	var got atomic.Int32
	old := killGroupFn
	killGroupFn = func(pgid int) error { got.Store(int32(pgid)); return old(pgid) }
	defer func() { killGroupFn = old }()

	c := exec.CommandContext(context.Background(), "sleep", "120")
	ownProcessGroup(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pid := c.Process.Pid
	if err := c.Cancel(); err != nil {
		t.Fatal(err)
	}
	err := c.Wait()
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("Wait: %v", err)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("not killed by SIGKILL: %v", err)
	}
	if int(got.Load()) != pid {
		t.Fatalf("group kill named %d, want the leader's pid %d", got.Load(), pid)
	}
}

// When the group kill itself fails, the leader alone is killed (it was stopped,
// so it must not be left stopped).
func TestCancelFallsBackToTheLeader(t *testing.T) {
	old := killGroupFn
	killGroupFn = func(int) error { return syscall.EPERM }
	defer func() { killGroupFn = old }()

	c := exec.CommandContext(context.Background(), "sleep", "120")
	ownProcessGroup(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the leader exited cleanly")
		}
	case <-time.After(10 * time.Second):
		_ = syscall.Kill(c.Process.Pid, syscall.SIGKILL)
		<-done
		t.Fatal("the leader was left stopped")
	}
}
