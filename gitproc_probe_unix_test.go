//go:build unix && !aix

// Package syscall has no WUNTRACED on aix, so this test cannot see a stop there.

package gitproto

import (
	"context"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
)

// Cancel stops the leader only where Go orders the signal with the reap, so that
// the stop fully pins the pid until the group kill; elsewhere it never stops it. The group kill does nothing here, so the probe alone decides what the child
// does next: a stopped one is reported as stopped, the other exits by itself.
func TestCancelStopsTheLeaderOnlyWhereThatPinsThePid(t *testing.T) {
	old := killGroupFn
	killGroupFn = func(int) error { return nil }
	defer func() { killGroupFn = old }()

	pins := false
	switch runtime.GOOS {
	case "linux", "android", "dragonfly", "freebsd", "netbsd":
		pins = true
	}
	// Where a stop is expected, the child must still be running when Cancel comes,
	// even on a stalled host; elsewhere the test waits for it to exit.
	nap := "1"
	if pins {
		nap = "60"
	}
	c := exec.CommandContext(context.Background(), "sleep", nap)
	ownProcessGroup(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(); err != nil {
		t.Fatal(err)
	}
	var ws syscall.WaitStatus
	for {
		_, err := syscall.Wait4(c.Process.Pid, &ws, syscall.WUNTRACED, nil)
		if err == nil {
			break
		}
		if err != syscall.EINTR {
			t.Fatal(err)
		}
	}
	if ws.Stopped() {
		_ = c.Process.Kill()
		_ = c.Wait()
	}

	if ws.Stopped() != pins {
		t.Fatalf("on %s: leader stopped = %v, want %v (status %#x)", runtime.GOOS, ws.Stopped(), pins, ws)
	}
	if !pins && (!ws.Exited() || ws.ExitStatus() != 0) {
		t.Fatalf("the probe disturbed the leader: status %#x", ws)
	}
}
