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
// A path that cannot be stat'ed (missing, unreadable) reports false: the open
// that follows returns the error callers already handle.
func NotRegular(path string) (fs.FileMode, bool) {
	if fi, err := os.Stat(path); err == nil {
		return fi.Mode(), !IsRegular(fi)
	}
	return 0, false
}
