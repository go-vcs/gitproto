//go:build unix

package repo

import (
	"errors"
	"os"
	"syscall"
)

// hostDev is st_dev of path, the file-system rule of git's discovery
// (GIT_DISCOVERY_ACROSS_FILESYSTEM).
func hostDev(path string) (uint64, bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false, err
	}
	return devOfInfo(fi)
}

func devOfInfo(fi os.FileInfo) (uint64, bool, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false, errors.New("no device in the file information")
	}
	return uint64(st.Dev), true, nil //nolint:unconvert // int32 on darwin
}
