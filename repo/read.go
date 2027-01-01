package repo

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/internal/winpath"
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
	eval     func(path string) (string, error)
	readlink func(root *os.Root, name string) (string, error)
	// hop runs before each component of a NoHops walk is opened (tests swap a
	// directory there).
	hop func(path string)
	// lstatPath, statPath and devOf are Discover's probes, by path: metadata
	// only, never an open, so a FIFO named `.git` cannot block the walk. devOf
	// reports the device of a directory, ok false where the system has none.
	lstatPath func(path string) (fs.FileInfo, error)
	statPath  func(path string) (fs.FileInfo, error)
	devOf     func(path string) (dev uint64, ok bool, err error)
}

// dotted names a directory entry so that the kernel resolves its last
// component as a directory ("name/."): os.Root opens the last component with no
// O_DIRECTORY and no O_NONBLOCK, so a directory swapped for a FIFO between a
// Stat and the open would block until a writer appears. With the suffix a FIFO
// is refused at once beneath an os.Root on every platform, and by path on unix.
// By path on wasip1 it is not: os.OpenRoot("fifo/.") blocks there (measured
// under wazero v1.12.0), which is why openDirPath stats first.
func dotted(name string) string {
	if name == "." || name == "" {
		return "."
	}
	return name + string(filepath.Separator) + "."
}

var sys = sysOps{
	// O_NONBLOCK: opening a FIFO for reading returns at once instead of
	// waiting for a writer; the fstat that follows refuses it.
	open: func(root *os.Root, name string) (*os.File, error) {
		return root.OpenFile(name, os.O_RDONLY|nonblock.Flag, 0)
	},
	stat:     func(root *os.Root, name string) (fs.FileInfo, error) { return root.Stat(name) },
	lstat:    func(root *os.Root, name string) (fs.FileInfo, error) { return root.Lstat(name) },
	openRoot: func(root *os.Root, name string) (*os.Root, error) { return root.OpenRoot(name) },
	openBase: openDirPath,
	fstat:    func(f *os.File) (fs.FileInfo, error) { return f.Stat() },
	readAll:  io.ReadAll,
	abs:      filepath.Abs,
	eval:     filepath.EvalSymlinks,
	readlink: func(root *os.Root, name string) (string, error) { return root.Readlink(name) },

	lstatPath: os.Lstat,
	statPath:  os.Stat,
	devOf:     hostDev,
}

// errPathNotDir is openDirPath's refusal of a path whose stat is not a
// directory.
var errPathNotDir = errors.New("not a directory")

// openDirPath opens the directory dir by path. It stats dir first (following
// symlinks, as the open does) and refuses anything that is not a directory
// without opening it: on wasip1 the open cannot be non-blocking and "name/."
// does not stop os.OpenRoot from waiting on a FIFO, whose WASI file type
// carries no directory bit. A stat that fails is returned as is. A swap
// between the stat and the open is not covered there; on unix the "/." suffix
// still refuses it at once.
func openDirPath(dir string) (*os.Root, error) {
	fi, err := os.Stat(dir)
	if err == nil && !fi.IsDir() {
		err = &fs.PathError{Op: "openroot", Path: dir, Err: errPathNotDir}
	}
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(dotted(dir))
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
	b, _, err := readSmallOwn(root, name, shown, max, nil, nonblock.SwapRetries)
	return b, err
}

// readSmallOwn is readSmall that also returns the fstat of the file it read,
// and runs own, when not nil, on the OPENED file and that fstat before a byte is
// read: an ownership verdict is then about the very file whose content is used,
// not about a path that could have been swapped between a check and the read.
//
// A file replaced between the Stat and the open (git updates a ref by renaming
// a new file over it) is read again from the start, at most retries times: each
// pass runs every check on what the name has become, and own runs only on the
// file that passed them.
func readSmallOwn(root *os.Root, name, shown string, max int64, own func(*os.File, fs.FileInfo) error, retries int) ([]byte, fs.FileInfo, error) {
	li, err := sys.stat(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		return nil, nil, classify(err, shown)
	}
	if !nonblock.IsRegular(li) {
		return nil, nil, fail(ErrNotRepository, shown, "not a regular file (%v)", li.Mode().Type())
	}
	if li.Size() > max {
		return nil, nil, &Error{Kind: packfile.ErrLimit, Path: shown, Msg: "file is larger than the bound"}
	}
	f, err := sys.open(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		return nil, nil, classify(err, shown)
	}
	defer f.Close()
	fi, err := sys.fstat(f)
	if err != nil {
		return nil, nil, classify(err, shown)
	}
	if !nonblock.IsRegular(fi) {
		return nil, nil, fail(ErrNotRepository, shown, "not a regular file (%v)", fi.Mode().Type())
	}
	if retries > 0 && !os.SameFile(li, fi) {
		f.Close() // now, not when the last pass returns
		return readSmallOwn(root, name, shown, max, own, retries-1)
	}
	if !os.SameFile(li, fi) {
		return nil, nil, fail(ErrNotRepository, shown, "changed while it was opened")
	}
	if own != nil {
		if err := own(f, fi); err != nil {
			return nil, nil, err
		}
	}
	lim := max
	if lim < math.MaxInt64 {
		lim++ // one byte over the bound tells "too large" from "exactly max"
	}
	b, err := sys.readAll(io.LimitReader(f, lim))
	if err != nil {
		return nil, nil, classify(err, shown)
	}
	if int64(len(b)) > max {
		return nil, nil, &Error{Kind: packfile.ErrLimit, Path: shown, Msg: "file is larger than the bound"}
	}
	return b, fi, nil
}

// headBytes returns the content of HEAD as parseable text. A HEAD that is a
// symlink (core.preferSymlinkRefs) is judged by its link text, as git's
// validate_headref does with lstat and readlink: it may point at a branch that
// does not exist yet, so reading through it would call an unborn branch "no
// HEAD". The link text is returned as the symbolic ref it stands for.
func headBytes(root *os.Root, shown string, max int64) ([]byte, error) {
	li, err := sys.lstat(root, "HEAD")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, classify(err, shown)
	}
	if li.Mode()&fs.ModeSymlink == 0 {
		return readSmall(root, "HEAD", shown, max)
	}
	target, err := sys.readlink(root, "HEAD")
	if err != nil {
		return nil, classify(err, shown)
	}
	if int64(len(target)) > max {
		return nil, &Error{Kind: packfile.ErrLimit, Path: shown, Msg: "link is larger than the bound"}
	}
	return []byte("ref: " + target), nil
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
	o    *Options
	lim  Limits
	plat platform
	// base is the os.Root on Confine, baseDir Confine resolved on disk; both
	// are empty when nothing confines the paths, and each directory is then
	// opened by its resolved path (never through "/").
	base    *os.Root
	baseDir string
	roots   []*os.Root
	// walked is, under NoHops, the FileInfo of every directory of the caller's
	// path as the symlink-refusing walk opened it; pins holds handles that
	// must stay open until Open returns (Windows).
	walked map[string]fs.FileInfo
	pins   []io.Closer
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
// one. On Windows a drive-relative path (`C:x`) is refused in every case, and a
// UNC or device path unless it lies on Confine's own volume: following it would
// make the server authenticate to a host the repository chose, and resolving
// it on disk (physical) would do so before Confine is checked. A path git for
// Windows would not open (validWin32Path) is refused there in every case, as
// git does.
func (c *opener) resolve(from, s string) (string, error) {
	if len(s) > maxPathBytes {
		return "", &Error{Kind: packfile.ErrLimit, Msg: "path is longer than 64 KiB"}
	}
	if isWindows && windowsHostile(s) && (driveRelative(s) || !c.onBaseVolume(s)) {
		return "", fail(ErrConfined, s, "UNC, device or drive-relative path")
	}
	if isWindows && !validWin32Path(s) {
		return "", fail(ErrNotRepository, s, "not a valid Windows path (trailing space or period, reserved name or character)")
	}
	s = filepath.FromSlash(s)
	// Neither Join nor Clean: they remove `x/..` lexically, before the
	// symlink x is followed, and git applies `..` to what x resolves to.
	// EvalSymlinks (walkSymlinks) pops `..` from the resolved prefix.
	// Absolute to git as well, which gives it the current drive; that of from is
	// the one git has when it runs in the repository.
	if isWindows && winpath.Rooted(s) {
		return volumeName(from) + s, nil
	}
	if filepath.IsAbs(s) {
		return s, nil
	}
	return from + string(filepath.Separator) + s, nil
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

// driveRelative reports `C:` or `C:x`: a path on a drive's current directory.
func driveRelative(p string) bool {
	return len(p) >= 2 && p[1] == ':' && asciiLetter(p[0]) && (len(p) == 2 || p[2] != '/' && p[2] != '\\')
}

// onBaseVolume reports a plain UNC path whose volume (`\\host\share`) is
// Confine's own, compared lexically -- nothing is resolved on disk before that
// -- and with ASCII-only case folding, which leaves the Kelvin sign apart from
// k as Windows does. A device-namespace path (`\\.\`, `\\?\`, `\??\`) never is:
// there Windows applies `..` past the host, so `\\.\UNC\host\share\..\..\evil`
// would carry Confine's volume and still name another machine.
func (c *opener) onBaseVolume(s string) bool {
	p := strings.ReplaceAll(s, "/", `\`)
	if !strings.HasPrefix(p, `\\`) || strings.HasPrefix(p[2:], ".") || strings.HasPrefix(p[2:], "?") {
		return false
	}
	v, b := volumeName(filepath.FromSlash(s)), volumeName(c.baseDir)
	return b != "" && len(v) == len(b) && hasUpperPrefix(v, asciiUpper(b))
}

// asciiUpper upper-cases ASCII letters only.
func asciiUpper(s string) string {
	u := []byte(s)
	for i, c := range u {
		if c >= 'a' && c <= 'z' {
			u[i] = c - ('a' - 'A')
		}
	}
	return string(u)
}

// volumeName is filepath.VolumeName; tests replace it to exercise Windows
// volumes on another platform.
var volumeName = filepath.VolumeName

// trusted resolves a path the CALLER passed (Open's argument, WorkTree,
// CommonDir, ObjectsDir) to its physical form on disk, as git does, so that a
// symlinked /srv/git works. With Confine the result must lie inside it.
func (c *opener) trusted(p string) (string, error) {
	abs, err := sys.abs(p)
	if err != nil {
		return "", failWrap(ErrNotRepository, p, err)
	}
	return c.physical(abs)
}

// noSymlinkHop refuses, under NoHops, a caller path that is or lies under a
// symlink: its physical form must equal its absolute, lexically cleaned form,
// except for the part that is Confine itself, which is trusted and resolved.
func (c *opener) noSymlinkHop(want, physical string) error {
	given := want
	if c.o.Confine != "" && c.baseDir != "" {
		if conf, err := sys.abs(c.o.Confine); err == nil {
			if rest, ok := under(conf, want); ok {
				want = filepath.Join(c.baseDir, rest)
			}
		}
	}
	if physical != want {
		return fail(ErrUnsupported, given, "NoHops: the path is, or lies under, a symlink (%s)", physical)
	}
	return nil
}

// follow resolves a path the REPOSITORY contains (a gitfile or commondir
// target, core.worktree) relative to from, on disk too, and with Confine it
// must then lie inside it: an untrusted target is judged by where it lands.
func (c *opener) follow(from, s string) (string, error) {
	abs, err := c.resolve(from, s)
	if err != nil {
		return "", err
	}
	return c.physical(abs)
}

func (c *opener) physical(abs string) (string, error) {
	if len(abs) > maxPathBytes {
		return "", &Error{Kind: packfile.ErrLimit, Msg: "path is longer than 64 KiB"}
	}
	real, err := sys.eval(abs)
	if err != nil {
		return "", classify(err, abs)
	}
	if c.baseDir != "" {
		if _, err := c.rel(real); err != nil {
			return "", err
		}
	}
	return real, nil
}

// dir opens the directory abs (already physical) and returns its handle,
// tracked for closing. Beneath the base the open is the first act, as a
// directory ("name/."), so nothing is looked at before the object that is then
// used: a FIFO or a file swapped in is refused at once, and the handle is what
// ownership and every later read go through. With no base the open is by path
// (openDirPath), which stats first so that a FIFO cannot block it on wasip1.
func (c *opener) dir(abs string) (*os.Root, error) {
	var r *os.Root
	var err error
	if c.base != nil {
		var rel string
		if rel, err = c.rel(abs); err != nil {
			return nil, err
		}
		r, err = sys.openRoot(c.base, dotted(rel))
	} else {
		r, err = sys.openBase(abs)
	}
	if err != nil {
		return nil, classify(err, abs)
	}
	c.roots = append(c.roots, r)
	return r, nil
}

// entry returns the directory holding abs, the name in it and the Lstat of that
// name: how Open tells a git dir from a gitfile.
func (c *opener) entry(abs string) (*os.Root, string, fs.FileInfo, error) {
	parent, name := filepath.Dir(abs), filepath.Base(abs)
	if parent == abs || abs == c.baseDir {
		parent, name = abs, "."
	}
	r, err := c.callerDir(parent)
	if err != nil {
		return nil, "", nil, err
	}
	fi, err := sys.lstat(r, name)
	if err != nil {
		return nil, "", nil, classify(err, abs)
	}
	return r, name, fi, nil
}

// owned runs the ownership check on the opened directory r.
func (c *opener) owned(path string, r *os.Root) error {
	f, err := sys.open(r, ".")
	if err != nil {
		return classify(err, path)
	}
	defer f.Close()
	fi, err := sys.fstat(f)
	if err != nil {
		return classify(err, path)
	}
	return ownershipCheck(c.plat, c.o, path, f, fi, c.o.WorkTree)
}
