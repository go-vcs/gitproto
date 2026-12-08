//go:build unix

package gitproto

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
)

// Cancel on a command that never started has no process to kill: nil, and no
// crash on the missing process.
func TestOwnProcessGroupCancelBeforeStart(t *testing.T) {
	c := exec.Command(os.Args[0], "-test.run=^$")
	ownProcessGroup(c)
	if err := noPanic(c.Cancel); err != nil {
		t.Fatalf("Cancel before Start: %v", err)
	}
}

// Cancel after the process was reaped: its group is gone, so the group kill
// fails and the fallback kill reports the process as done.
func TestOwnProcessGroupCancelFallsBack(t *testing.T) {
	c := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^$")
	ownProcessGroup(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Cancel after Wait: %v, want os.ErrProcessDone", err)
	}
}
