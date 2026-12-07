//go:build !unix && !windows

package repo

import (
	"errors"
	"io/fs"
	"os"
)

// On a system without a known owner API every repository is refused unless
// SafeDirectories lists it or SkipOwnership is set.
func hostPlatform() platform {
	return platform{
		owner: func(*os.File, fs.FileInfo) (string, error) {
			return "", errors.New("file ownership is not available on this system")
		},
		self: func() ([]string, error) { return nil, nil },
	}
}
