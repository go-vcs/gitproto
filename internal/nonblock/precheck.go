package nonblock

import (
	"io/fs"
	"os"
)

// NotRegular reports whether a stat of path (following symlinks, as an open
// does) shows something that is not a regular file, and returns its mode.
//
// It is the stat-before-open that narrows the wasip1 residual (see Flag in
// other.go): where Flag is zero, an open of a FIFO with no writer blocks, so a
// caller that opens by name first asks NotRegular and refuses without opening.
// What remains is a swap between the stat and the open; the caller's fstat of
// the opened handle stays the check that decides. It runs on every platform,
// one stat before an open that is itself rare (a config, a gitfile), so there
// is a single code path and a unix test can exercise it.
//
// A path that cannot be stat'ed (missing, unreadable) reports false: the open
// that follows returns the error callers already handle.
func NotRegular(path string) (fs.FileMode, bool) {
	if fi, err := os.Stat(path); err == nil {
		return fi.Mode(), !fi.Mode().IsRegular()
	}
	return 0, false
}
