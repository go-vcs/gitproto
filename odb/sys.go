package odb

import (
	"io"
	"io/fs"
	"os"
	"syscall"
)

// sys holds the file-system calls whose failure a test cannot provoke by
// building a directory: a file that opens but cannot be stat'ed, a read that
// fails half-way, an object that vanishes between the Lstat and the open. It is
// a variable only so that a test can replace one call and restore it.
var sys = struct {
	open    func(root *os.Root, name string) (*os.File, error)
	stat    func(f *os.File) (fs.FileInfo, error)
	readAt  func(f *os.File, b []byte, off int64) (int, error)
	readAll func(r io.Reader, size int64) ([]byte, error)
}{
	// O_NONBLOCK: opening a FIFO for reading returns at once instead of
	// waiting for a writer; the caller's fstat then refuses it.
	open: func(root *os.Root, name string) (*os.File, error) {
		return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	},
	stat:   func(f *os.File) (fs.FileInfo, error) { return f.Stat() },
	readAt: func(f *os.File, b []byte, off int64) (int, error) { return f.ReadAt(b, off) },
	// readAll reads r, which holds about size bytes, without the doubling
	// growth of io.ReadAll (a transient 2x of an idx that may be a GiB).
	readAll: func(r io.Reader, size int64) ([]byte, error) {
		b := make([]byte, 0, size+1)
		for {
			if len(b) == cap(b) {
				b = append(b, 0)[:len(b)]
			}
			n, err := r.Read(b[len(b):cap(b)])
			b = b[:len(b)+n]
			if err == io.EOF {
				return b, nil
			}
			if err != nil {
				return nil, err
			}
		}
	},
}

// openRegular opens name beneath root and returns the file with its fstat. It
// reads only a regular file, and refuses anything else without blocking: a
// symlink (git follows them; this store does not, README "Refusals"), a FIFO, a
// device, a directory. The name is looked at with Lstat before the open, the
// open does not wait on a FIFO, and the opened descriptor is stat'ed again and
// must be the file the Lstat saw, so a swap between the two cannot slip a
// non-regular file in. root resolves every directory on the path beneath
// itself: a symlinked directory that leaves the objects directory is refused.
// A missing file is an error satisfying fs.ErrNotExist.
func openRegular(root *os.Root, name, what string) (*os.File, fs.FileInfo, error) {
	li, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, corrupt("%s is not a regular file (%v)", what, li.Mode().Type())
	}
	f, err := sys.open(root, name)
	if err != nil {
		return nil, nil, err
	}
	fi, err := sys.stat(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, corrupt("%s is not a regular file (%v)", what, fi.Mode().Type())
	}
	if !os.SameFile(li, fi) {
		f.Close()
		return nil, nil, corrupt("%s changed while it was opened", what)
	}
	return f, fi, nil
}
