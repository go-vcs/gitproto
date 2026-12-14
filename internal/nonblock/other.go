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
// fstat that would refuse it. Every caller therefore stats the name first
// (odb's openBelow, repo's read, and NotRegular for gitproto's openRegular and
// odb's readConfig), which narrows the risk to a swap between the stat and the
// open: a FIFO left in place is refused without being opened. A host that
// swaps a regular file for a FIFO in that window can still block the open; on
// wasip1 the host's filesystem is trusted not to do that.
const Flag = 0
