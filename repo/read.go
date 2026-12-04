package repo

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/go-vcs/gitproto/packfile"
)

// sysOps is every file-system call of this package whose failure cannot be
// provoked from outside (an fstat that fails after a successful open, a
// directory swapped between the Stat and the open, a failing Getwd). Tests
// replace the fields to force each error and to assert the kind it surfaces as
// and that the handles opened so far are closed (as odb's sys does).
type sysOps struct {
	open     func(root *os.Root, name string) (*os.File, error)
	stat     func(root *os.Root, name string) (fs.FileInfo, error)
	lstat    func(root *os.Root, name string) (fs.FileInfo, error)
	openRoot func(root *os.Root, name string) (*os.Root, error)
	openBase func(dir string) (*os.Root, error)
	fstat    func(f *os.File) (fs.FileInfo, error)
	readAll  func(r io.Reader) ([]byte, error)
	abs      func(path string) (string, error)
}

var sys = sysOps{
	// O_NONBLOCK: opening a FIFO for reading returns at once instead of
	// waiting for a writer; the fstat that follows refuses it.
	open: func(root *os.Root, name string) (*os.File, error) {
		return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	},
	stat:     func(root *os.Root, name string) (fs.FileInfo, error) { return root.Stat(name) },
	lstat:    func(root *os.Root, name string) (fs.FileInfo, error) { return root.Lstat(name) },
	openRoot: func(root *os.Root, name string) (*os.Root, error) { return root.OpenRoot(name) },
	openBase: os.OpenRoot,
	fstat:    func(f *os.File) (fs.FileInfo, error) { return f.Stat() },
	readAll:  io.ReadAll,
	abs:      filepath.Abs,
}

// isEscape reports an os.Root refusal to leave the root (a ".." or a symlink
// that points outside). os.Root exports no sentinel for it.
func isEscape(err error) bool {
	return err != nil && strings.Contains(err.Error(), "escapes from parent")
}

// classify turns an error from an os.Root call into this package's kinds.
// A missing file stays fs.ErrNotExist for the caller that treats it as absent.
func classify(err error, path string) error {
	var e *Error
	switch {
	case errors.As(err, &e):
		return err
	case isEscape(err):
		return failWrap(ErrConfined, path, err)
	default:
		return failWrap(ErrNotRepository, path, err)
	}
}

// readSmall reads the regular file name beneath root, at most max bytes. It
// never blocks and never reads more than max+1 bytes: the name is Stat'ed
// (following symlinks only inside root), the open does not wait on a FIFO, and
// the opened descriptor must be the same regular file. A missing file is an
// error satisfying fs.ErrNotExist; a non-regular file is ErrNotRepository; a
// file over max is packfile.ErrLimit, refused from its size before any read.
func readSmall(root *os.Root, name, shown string, max int64) ([]byte, error) {
	li, err := sys.stat(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, classify(err, shown)
	}
	if !li.Mode().IsRegular() {
		return nil, fail(ErrNotRepository, shown, "not a regular file (%v)", li.Mode().Type())
	}
	if li.Size() > max {
		return nil, &Error{Kind: packfile.ErrLimit, Path: shown, Msg: "file is larger than the bound"}
	}
	f, err := sys.open(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, classify(err, shown)
	}
	defer f.Close()
	fi, err := sys.fstat(f)
	if err != nil {
		return nil, classify(err, shown)
	}
	if !fi.Mode().IsRegular() {
		return nil, fail(ErrNotRepository, shown, "not a regular file (%v)", fi.Mode().Type())
	}
	if !os.SameFile(li, fi) {
		return nil, fail(ErrNotRepository, shown, "changed while it was opened")
	}
	b, err := sys.readAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, classify(err, shown)
	}
	if int64(len(b)) > max {
		return nil, &Error{Kind: packfile.ErrLimit, Path: shown, Msg: "file is larger than the bound"}
	}
	return b, nil
}

// exists reports whether name exists beneath root without following a final
// symlink; anything but absence (a FIFO included) counts as existing.
func exists(root *os.Root, name, shown string) (bool, error) {
	_, err := sys.lstat(root, name)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, classify(err, shown)
	}
}

// opener carries one Open call's state.
type opener struct {
	o       *Options
	lim     Limits
	plat    platform
	base    *os.Root
	baseDir string
	roots   []*os.Root
}

func (c *opener) closeAll() error {
	var errs []error
	for _, r := range c.roots {
		errs = append(errs, r.Close())
	}
	c.roots = nil
	if c.base != nil {
		errs = append(errs, c.base.Close())
		c.base = nil
	}
	return errors.Join(errs...)
}

// rel makes abs relative to the base root; outside it is ErrConfined.
func (c *opener) rel(abs string) (string, error) {
	if len(abs) > maxPathBytes {
		return "", &Error{Kind: packfile.ErrLimit, Msg: "path is longer than 64 KiB"}
	}
	r, err := filepath.Rel(c.baseDir, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fail(ErrConfined, abs, "outside %s", c.baseDir)
	}
	return r, nil
}

// resolve turns a path found in a file (relative to from) into an absolute
// one. On Windows a UNC, device or drive-relative path is refused when nothing
// confines it: following it would make the server authenticate to a host the
// repository chose.
func (c *opener) resolve(from, s string) (string, error) {
	if len(s) > maxPathBytes {
		return "", &Error{Kind: packfile.ErrLimit, Msg: "path is longer than 64 KiB"}
	}
	if isWindows && c.o.Confine == "" && windowsHostile(s) {
		return "", fail(ErrConfined, s, "UNC, device or drive-relative path")
	}
	s = filepath.FromSlash(s)
	if filepath.IsAbs(s) {
		return filepath.Clean(s), nil
	}
	return filepath.Join(from, s), nil
}

// windowsHostile reports a path form that names another machine or device, or
// a drive's current directory: `\\host\share`, `\\.\dev`, `\\?\`, `\??\`, `C:x`.
func windowsHostile(p string) bool {
	p = strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, `\?`) {
		return true
	}
	if len(p) >= 2 && p[1] == ':' && (p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z') {
		return len(p) == 2 || p[2] != '\\'
	}
	return false
}

// dir opens the directory abs beneath the base root and returns its handle
// (tracked for closing) and its Stat. The handle is the validated object: the
// path is not resolved again.
func (c *opener) dir(abs string) (*os.Root, fs.FileInfo, error) {
	rel, err := c.rel(abs)
	if err != nil {
		return nil, nil, err
	}
	fi, err := sys.stat(c.base, rel)
	if err != nil {
		return nil, nil, classify(err, abs)
	}
	if !fi.IsDir() {
		return nil, nil, fail(ErrNotRepository, abs, "not a directory (%v)", fi.Mode().Type())
	}
	r, err := sys.openRoot(c.base, rel)
	if err != nil {
		return nil, nil, classify(err, abs)
	}
	c.roots = append(c.roots, r)
	if fi2, err := sys.stat(r, "."); err != nil || !os.SameFile(fi, fi2) {
		return nil, nil, fail(ErrNotRepository, abs, "changed while it was opened")
	}
	return r, fi, nil
}

// stat is Stat beneath the base root.
func (c *opener) stat(abs string) (fs.FileInfo, error) {
	rel, err := c.rel(abs)
	if err != nil {
		return nil, err
	}
	fi, err := sys.stat(c.base, rel)
	if err != nil {
		return nil, classify(err, abs)
	}
	return fi, nil
}
