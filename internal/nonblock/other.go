//go:build !unix

// Package nonblock holds the one O_NONBLOCK flag every read of a file that
// may have been swapped for a FIFO opens with (see unix.go).
package nonblock

// Flag is zero on every platform outside the unix build tag (wasip1, windows,
// plan9, js). wasip1, js and plan9 have no O_NONBLOCK in syscall; windows has
// one, but a path in a repository cannot be a FIFO that blocks its open there.
//
// On windows and plan9 that costs nothing. On wasip1 it is a residual risk:
// the host's filesystem may hold a FIFO, and Go's wasip1 open never asks for
// FDFLAG_NONBLOCK (syscall/fs_wasip1.go derives fdflags from O_APPEND and
// O_SYNC only), so an open of a FIFO with no writer can block before the
// fstat that would refuse it. Callers that stat the name first (odb's
// openBelow, repo's read) narrow that to a swap between the stat and the
// open; the others (gitproto's openRegular, odb's readConfig) would block on
// a FIFO left in place. On wasip1 the repository is trusted not to hold FIFOs.
const Flag = 0
