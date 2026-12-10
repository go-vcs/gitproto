//go:build unix

package gitproto

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup puts git in its own process group and makes the deadline kill
// the whole group, so a helper git started (a promisor or credential command, a
// remote helper) dies with it instead of keeping the output pipes open.
func ownProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		// A negative pid signals the group; fall back to the process alone.
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil {
			return c.Process.Kill()
		}
		return nil
	}
}
