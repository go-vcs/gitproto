//go:build !wasip1

package nonblock

import "io/fs"

// IsRegular reports whether fi describes a regular file. Outside wasip1 the
// mode carries a type bit for a FIFO, so the mode decides (see the wasip1
// file for why it does not there).
func IsRegular(fi fs.FileInfo) bool { return fi.Mode().IsRegular() }
