//go:build unix

package gitproto

import (
	"context"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Cancel must end the leader every time, by the group kill and by the fallback
// alike. WritePack sets no WaitDelay, so nothing kills a leader a second time
// there: one that outlives Cancel blocks Wait for good. The loss this looks for
// is rare (seen once, on a macOS 26 runner), hence many rounds, several at once.
func TestCancelAlwaysEndsTheLeader(t *testing.T) {
	for _, tc := range []struct {
		name string
		kill func(int) error
	}{
		{"group", killGroupFn},
		{"fallback", func(int) error { return syscall.EPERM }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := killGroupFn
			killGroupFn = tc.kill
			defer func() { killGroupFn = old }()

			const workers, rounds = 8, 2000
			var next atomic.Int32
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					for next.Add(1) <= rounds && !t.Failed() {
						cancelOneLeader(t)
					}
				})
			}
			wg.Wait()
		})
	}
}

// cancelOneLeader starts a child, cancels it at once and reports an error when it
// is still there 10 s later.
func cancelOneLeader(t *testing.T) {
	c := exec.CommandContext(context.Background(), "sleep", "120")
	ownProcessGroup(c)
	if err := c.Start(); err != nil {
		t.Errorf("start: %v", err)
		return
	}
	cancelErr := c.Cancel()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if cancelErr != nil || err == nil {
			t.Errorf("Cancel: %v, Wait: %v; want nil and a killed child", cancelErr, err)
		}
	case <-time.After(10 * time.Second):
		_ = c.Process.Kill()
		<-done
		t.Errorf("the leader outlived Cancel (which returned %v)", cancelErr)
	}
}
