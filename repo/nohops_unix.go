//go:build unix

package repo

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// walkDirs opens comps below startPath, each with openat(2) relative to the
// parent descriptor and O_NOFOLLOW|O_DIRECTORY, so the kernel refuses a symlink
// at the moment the component is opened (openat(2); ELOOP, or ENOTDIR with
// O_DIRECTORY on Linux). start, when not nil, is the descriptor the walk begins
// from (the Confine handle); otherwise it begins at "/". Every descriptor is
// closed before it returns; the FileInfo of each handle (the start first) is
// returned. hook runs before each component is opened (tests swap there).
func walkDirs(start *os.Root, startPath string, comps []string, hook func(string)) ([]fs.FileInfo, io.Closer, error) {
	var cur *os.File
	var err error
	if start != nil {
		cur, err = start.Open(".") // a handle of our own on the Confine directory
	} else {
		var fd int
		if fd, err = unix.Open(startPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err == nil {
			cur = os.NewFile(uintptr(fd), startPath)
		}
	}
	if err != nil {
		return nil, nil, classify(err, startPath)
	}
	fi, err := sys.fstat(cur)
	if err != nil {
		cur.Close()
		return nil, nil, classify(err, startPath)
	}
	infos := []fs.FileInfo{fi}
	p := startPath
	for i, name := range comps {
		p = filepath.Join(p, name)
		if name == ".." || name == "." {
			cur.Close()
			return nil, nil, fail(ErrUnsupported, p, "NoHops: a dot component")
		}
		if hook != nil {
			hook(p)
		}
		fd, err := unix.Openat(int(cur.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			// A symlink answers ELOOP (BSD, macOS) or ENOTDIR (Linux with
			// O_DIRECTORY): tell it from a plain file by its own type.
			var st unix.Stat_t
			if errors.Is(err, unix.ELOOP) ||
				(errors.Is(err, unix.ENOTDIR) && unix.Fstatat(int(cur.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK) {
				cur.Close()
				return nil, nil, fail(ErrUnsupported, p, "NoHops: the path is, or lies under, a symlink")
			}
			// The last component may be a regular file (a gitfile, refused
			// later); it is not a symlink, and nothing below it is walked.
			if errors.Is(err, unix.ENOTDIR) && i == len(comps)-1 {
				break
			}
			cur.Close()
			return nil, nil, classify(&fs.PathError{Op: "openat", Path: p, Err: err}, p)
		}
		next := os.NewFile(uintptr(fd), p)
		cur.Close()
		cur = next
		fi, err := sys.fstat(cur)
		if err != nil {
			cur.Close()
			return nil, nil, classify(err, p)
		}
		infos = append(infos, fi)
	}
	cur.Close()
	return infos, nil, nil
}
