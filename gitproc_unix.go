//go:build unix

package gitproto

import (
	"os/exec"
	"syscall"
)

// killGroupFn is the seam for the group kill, so a test can see whether Cancel
// signalled a group at all.
var killGroupFn = func(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// ownProcessGroup puts git in its own process group and makes the deadline kill
// the whole group, so a helper git started (a promisor or credential command, a
// remote helper) dies with it instead of keeping the output pipes open.
//
// kill(-pid) names a group by the leader's pid, and a pid is free for reuse once
// the leader is reaped and no other member keeps the group alive. exec runs
// Cancel from its context watcher, which can fire just after Wait reaped the
// leader; an unguarded kill(-pid) could then hit an unrelated group that took the
// number. Process.Signal is atomic with the reap (os holds its signal lock across
// wait4), so a SIGSTOP sent through it either fails with os.ErrProcessDone (the
// leader is reaped: signal nothing) or stops a leader that cannot be reaped until
// the group is killed, which pins the pid for the kill(-pid) below. The one case
// it does not pin is a leader that had already exited unreaped with an empty
// group; Wait reaps such a zombie within the same instant.
func ownProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		// A reaped leader fails here with os.ErrProcessDone, and Kill then reports
		// the same, signalling nothing.
		if err := c.Process.Signal(syscall.SIGSTOP); err != nil {
			return c.Process.Kill()
		}
		// A negative pid signals the group; fall back to the process alone.
		if err := killGroupFn(c.Process.Pid); err != nil {
			return c.Process.Kill()
		}
		return nil
	}
}
