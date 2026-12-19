//go:build unix && !(linux || dragonfly || freebsd || netbsd)

package gitproto

import "syscall"

// cancelProbe is what Cancel sends the leader before it signals the group. Go
// cannot wait without reaping here (Go src/os/wait_unimp.go), so a stop would
// only narrow the pid-reuse window, not close it. Signal 0 asks whether the leader
// is still there and never leaves a stopped child; ownProcessGroup states the cost.
const cancelProbe = syscall.Signal(0)
