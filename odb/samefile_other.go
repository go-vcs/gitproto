//go:build !unix

package odb

import (
	"io/fs"
	"os"
)

// dirProbe asks what file a name beneath the objects directory is now. See
// samefile_unix.go, where it takes one system call; here it is os.Root.Lstat.
type dirProbe struct{ root *os.Root }

func newDirProbe(root *os.Root) (*dirProbe, error) { return &dirProbe{root: root}, nil }

// same reports whether name, not followed if it is a symlink, is the file fi
// describes.
func (d *dirProbe) same(name string, fi fs.FileInfo) bool {
	now, err := d.root.Lstat(name)
	return err == nil && os.SameFile(now, fi)
}

// close has nothing to close: the root is the store's.
func (d *dirProbe) close() error { return nil }
