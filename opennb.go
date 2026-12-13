package gitproto

import (
	"os"

	"github.com/go-vcs/gitproto/internal/nonblock"
)

// openNonblock opens p read-only with O_NONBLOCK (a no-op where there is none),
// so that opening a FIFO with no writer returns at once instead of blocking
// (repo.ReadFile and odb open the same way, through internal/nonblock).
func openNonblock(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|nonblock.Flag, 0)
}
