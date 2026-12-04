//go:build !unix && !windows

package repo

import (
	"io"
	"io/fs"
	"os"
)

// walkDirs: without openat or CreateFile semantics NoHops cannot be honoured
// race-free, so it is refused.
func walkDirs(_ *os.Root, startPath string, _ []string, _ func(string)) ([]fs.FileInfo, io.Closer, error) {
	return nil, nil, fail(ErrUnsupported, startPath, "NoHops needs handle-relative opens, unavailable here")
}
