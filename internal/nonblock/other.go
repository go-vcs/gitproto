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
// fstat that would refuse it. The opens of a file therefore stat the name
// first (odb's openBelow, repo's readSmallOwn, and NotRegular for gitproto's
// openRegular and odb's readConfig) and decide with IsRegular, which on wasip1
// reads the WASI file type because a FIFO is FILETYPE_UNKNOWN there and carries
// no mode type bit. The opens of a directory by path (repo's openDirPath,
// odb.Open) stat first too and refuse what is not a directory: on wasip1 the
// "name/." suffix does not stop os.OpenRoot from waiting on a FIFO. Measured
// under wazero v1.12.0 only: a FIFO is refused before the open.
// Other WASI runtimes are not measured. A host that swaps a regular file for a
// FIFO between the stat and the open can still block the open; on wasip1 the
// host's filesystem is trusted not to do that.
const Flag = 0
