package odb

import (
	"io"
	"io/fs"
	"os"

	"github.com/go-vcs/gitproto/internal/nonblock"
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
	// statPath and openBase are Open's by-path steps: a test swaps the
	// directory for a FIFO between the two.
	statPath func(path string) (fs.FileInfo, error)
	openBase func(path string) (*os.Root, error)
	// openPath is readConfig's open of a path outside the objects directory.
	openPath func(path string) (*os.File, error)
}{
	statPath: os.Stat,
	openPath: func(path string) (*os.File, error) {
		return os.OpenFile(path, os.O_RDONLY|nonblock.Flag, 0)
	},
	// The trailing "/." makes the kernel resolve the last component as a
	// directory: without it a directory swapped for a FIFO between the Stat and
	// this open blocks until a writer appears (os.OpenRoot opens with no
	// O_DIRECTORY and no O_NONBLOCK). On unix only: on wasip1 os.OpenRoot of
	// "fifo/." still blocks (measured under wazero v1.12.0), so there Open's
	// Stat, which refuses a FIFO as not a directory, is the check, and a swap
	// after it is not covered.
	openBase: func(path string) (*os.Root, error) {
		return os.OpenRoot(path + string(os.PathSeparator) + ".")
	},
	// O_NONBLOCK: opening a FIFO for reading returns at once instead of
	// waiting for a writer; the caller's fstat then refuses it.
	open: func(root *os.Root, name string) (*os.File, error) {
		return root.OpenFile(name, os.O_RDONLY|nonblock.Flag, 0)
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
	return openBelow(root, name, what, false, nonblock.SwapRetries)
}

// openDir is openRegular for a directory (objects/pack). A symlink to a
// directory that stays inside the objects directory is followed, as it always
// was; anything that is not a directory once followed is refused.
func openDir(root *os.Root, name, what string) (*os.File, fs.FileInfo, error) {
	return openBelow(root, name, what, true, nonblock.SwapRetries)
}

// openBelow is the ONE way this package opens a path beneath the objects
// root: never blocking (internal/nonblock.Flag, O_NONBLOCK wherever the
// platform has one), the kind checked on the name and again on
// the opened descriptor, and the two must be the same file. A call site that
// opened by hand would be one more place a FIFO could hang the store.
//
// A file replaced between the look and the open (git renames a new pack, idx or
// alternates over the old one) is opened again from the start, at most retries
// times; each pass runs every check on what the name has become.
func openBelow(root *os.Root, name, what string, dir bool, retries int) (*os.File, fs.FileInfo, error) {
	kind := "regular file"
	var li fs.FileInfo
	var err error
	if dir {
		kind = "directory"
		li, err = root.Stat(name)
	} else {
		li, err = root.Lstat(name)
	}
	if err != nil {
		return nil, nil, err
	}
	if li.IsDir() != dir || (!dir && !nonblock.IsRegular(li)) {
		return nil, nil, corrupt("%s is not a %s (%v)", what, kind, li.Mode().Type())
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
	if fi.IsDir() != dir || (!dir && !nonblock.IsRegular(fi)) {
		f.Close()
		return nil, nil, corrupt("%s is not a %s (%v)", what, kind, fi.Mode().Type())
	}
	if retries > 0 && !os.SameFile(li, fi) {
		f.Close()
		return openBelow(root, name, what, dir, retries-1)
	}
	if !os.SameFile(li, fi) {
		f.Close()
		return nil, nil, corrupt("%s changed while it was opened", what)
	}
	return f, fi, nil
}
