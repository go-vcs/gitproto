//go:build !unix

package gitproto

import "os/exec"

// ownProcessGroup: without process groups (Windows) the deadline kills git
// itself and WaitDelay (set by cmd) bounds the wait for pipes a surviving
// child still holds. Killing the whole tree there needs a job object; this is
// the documented limit.
func ownProcessGroup(*exec.Cmd) {}
