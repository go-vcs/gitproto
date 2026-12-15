package nonblock

import (
	"io/fs"
	"os"
)

// NotRegular reports whether a stat of path (following symlinks, as an open
// does) shows something that is not a regular file, and returns its mode. The
// decision is IsRegular's, so on wasip1 it reads the WASI file type.
//
// It is the stat-before-open for platforms where Flag is zero (see other.go):
// there an open of a FIFO with no writer can block, so a caller that opens by
// name first asks NotRegular and refuses without opening. A swap between the
// stat and the open is not covered; the caller's fstat of the opened handle
// stays the check that decides. It runs on every platform, one stat before an
// open that is itself rare (a config, a gitfile), so there is a single code
// path and a unix test can exercise it.
//
// It fails closed: a path that cannot be stat'ed (missing, unreadable parent)
// returns the os.Stat error as is, so errors.Is(err, fs.ErrNotExist) still
// matches a missing file, and the caller returns it without opening a path
// that was never checked. The mode and the bool are zero then.
func NotRegular(path string) (fs.FileMode, bool, error) {
	fi, err := os.Stat(path)
	if err == nil {
		return fi.Mode(), !IsRegular(fi), nil
	}
	return 0, false, err
}
