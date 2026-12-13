//go:build unix

package gitproto

import (
	"os"
	"syscall"
)

// openNonblock opens p read-only with O_NONBLOCK, so that opening a FIFO with no
// writer returns at once instead of blocking (refs_files opens the same way).
func openNonblock(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
