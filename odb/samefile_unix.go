//go:build unix

package odb

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// dirProbe asks what file a name beneath the objects directory is now, in one
// system call. os.Root.Lstat of "pack/x.pack" makes three (it opens pack, looks
// the name up in it and closes it), and the store asks at every object it reads.
//
// The kernel resolves the path, so unlike os.Root it follows a pack directory
// that has become a symlink out of the objects directory. The answer is only
// ever whether the name is a file the store has already opened beneath its root,
// so nothing is read through such a link.
type dirProbe struct {
	f *os.File
	c syscall.RawConn
}

// Test seams: a test makes a signal interrupt fstatat, and rawConn fail.
var (
	fstatat = unix.Fstatat
	rawConn = (*os.File).SyscallConn
)

func newDirProbe(root *os.Root) (*dirProbe, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	c, err := rawConn(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &dirProbe{f: f, c: c}, nil
}

// same reports whether name, not followed if it is a symlink, is the file fi
// describes. While the store holds that file open, its inode number cannot be
// given to another one; if a scan has just dropped the pack and closed it, a yes
// means nothing, and the lease refuses the pack. Control holds the descriptor for the call: a Close
// in another goroutine cannot have it reused meanwhile, and after one the answer
// is no.
func (d *dirProbe) same(name string, fi fs.FileInfo) bool {
	want, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	var now unix.Stat_t
	var err error
	cerr := d.c.Control(func(fd uintptr) {
		for {
			err = fstatat(int(fd), name, &now, unix.AT_SYMLINK_NOFOLLOW)
			if err == unix.EINTR {
				continue
			}
			return
		}
	})
	return cerr == nil && err == nil && uint64(now.Dev) == uint64(want.Dev) && uint64(now.Ino) == uint64(want.Ino)
}

func (d *dirProbe) close() error { return d.f.Close() }
