//go:build !unix

// Package nonblock holds the one O_NONBLOCK flag every read of a file that
// may have been swapped for a FIFO opens with (see unix.go).
package nonblock

// Flag is zero where the syscall package has no O_NONBLOCK to pass to open
// (wasip1, windows, plan9, js).
//
// On windows and plan9 that costs nothing: a path in a repository cannot be a
// FIFO that blocks the open. On wasip1 it is a residual risk: the host's
// filesystem may hold a FIFO, and Go's wasip1 open never asks for
// FDFLAG_NONBLOCK, so an open of a FIFO with no writer can block before the
// fstat that would refuse it. Callers that Lstat the name first (odb's
// openBelow) narrow that to a swap between the Lstat and the open; the others
// trust the host. On wasip1 the repository is trusted not to hold FIFOs.
const Flag = 0
