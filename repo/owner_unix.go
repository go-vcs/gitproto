//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

func hostPlatform() platform {
	return platform{
		owner: func(_ *os.File, fi fs.FileInfo) (string, error) {
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok {
				return "", errors.New("no owner in the file information")
			}
			return strconv.FormatUint(uint64(st.Uid), 10), nil
		},
		self: func() ([]string, error) {
			return []string{strconv.Itoa(os.Geteuid())}, nil
		},
	}
}
