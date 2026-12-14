//go:build wasip1

package nonblock

import (
	"io/fs"
	"syscall"
)

// IsRegular reports whether fi describes a regular file. WASI preview 1 has
// no FIFO file type: a host reports a FIFO as FILETYPE_UNKNOWN, and Go's
// fillFileStatFromSys (os/stat_wasip1.go) then sets no type bit, so
// fi.Mode().IsRegular() is true for a FIFO (measured under wazero v1.12.0:
// regular file 4, FIFO 0, directory 3). The WASI file type is therefore
// required to be FILETYPE_REGULAR_FILE; a FileInfo that does not carry one is
// refused.
func IsRegular(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Filetype == syscall.FILETYPE_REGULAR_FILE && fi.Mode().IsRegular()
}
