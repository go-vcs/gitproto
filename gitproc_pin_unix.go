//go:build linux || dragonfly || freebsd || netbsd

package gitproto

import "syscall"

// cancelProbe is what Cancel sends the leader before it signals the group. Go can
// wait here without reaping (Go src/os/wait_waitid.go, wait_wait6.go) or holds a
// pidfd, so a leader that the signal stops is not reaped before the group kill and
// keeps its pid. ownProcessGroup names the case this does not cover.
const cancelProbe = syscall.SIGSTOP
