package repo

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-vcs/gitproto/packfile"
)

// The methods below read a repository's own files (HEAD, refs, packed-refs,
// config) through the directory handles Open validated, never by path: a name
// is routed to GitDir or CommonDir as Path does, and every read is an open on
// the handle, an fstat of what was opened, and a bounded read. A ref swapped
// for a FIFO or for a larger file after it was listed is refused, not waited
// on and not read whole.

// rootFor returns the handle that holds name and the name relative to it. Names
// are slash separated, relative to the repository, without ".." or NUL; the
// object store has its own method (Objects).
func (r *Repository) rootFor(name string) (*os.Root, string, string, error) {
	if r.gitRoot == nil || r.commonRoot == nil {
		return nil, "", "", errors.New("repo: read on a closed Repository")
	}
	clean := strings.Trim(filepath.ToSlash(name), "/")
	if clean == "" {
		clean = "."
	}
	if strings.ContainsRune(clean, 0) {
		return nil, "", "", fail(ErrConfined, name, "NUL in a name")
	}
	if clean != "." {
		for _, e := range strings.Split(clean, "/") {
			if e == ".." || e == "" || e == "." {
				return nil, "", "", fail(ErrConfined, name, "not a clean relative name")
			}
		}
	}
	if clean == "objects" || strings.HasPrefix(clean, "objects/") {
		return nil, "", "", fail(ErrConfined, name, "the object store is read through Objects")
	}
	base := r.CommonDir
	root := r.commonRoot
	if clean != "." && perWorktree(clean) {
		base, root = r.GitDir, r.gitRoot
	}
	if clean == "." {
		return root, ".", base, nil
	}
	return root, filepath.FromSlash(clean), filepath.Join(base, filepath.FromSlash(clean)), nil
}

// ReadFile reads the regular file name (see Path for the names), at most max
// bytes. A missing file satisfies fs.ErrNotExist; a file that is not regular
// (a FIFO, a device, a directory) is ErrNotRepository and is never opened for
// reading beyond the fstat; a file over max is packfile.ErrLimit.
func (r *Repository) ReadFile(name string, max int64) ([]byte, error) {
	root, rel, shown, err := r.rootFor(name)
	if err != nil {
		return nil, err
	}
	return readSmall(root, rel, shown, max)
}

// Lstat is Lstat of name, without following a final symlink.
func (r *Repository) Lstat(name string) (fs.FileInfo, error) {
	root, rel, shown, err := r.rootFor(name)
	if err != nil {
		return nil, err
	}
	fi, err := sys.lstat(root, rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, classify(err, shown)
	}
	return fi, nil
}

// ReadDir lists the directory name, at most max entries (packfile.ErrLimit
// above). The directory is opened as a directory ("name/.", which refuses a
// FIFO at once), and what was opened must be a directory.
func (r *Repository) ReadDir(name string, max int) ([]fs.DirEntry, error) {
	root, rel, shown, err := r.rootFor(name)
	if err != nil {
		return nil, err
	}
	f, err := sys.open(root, dotted(rel))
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
	if !fi.IsDir() {
		return nil, fail(ErrNotRepository, shown, "not a directory (%v)", fi.Mode().Type())
	}
	ents, err := f.ReadDir(max + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, classify(err, shown)
	}
	if len(ents) > max {
		return nil, &Error{Kind: packfile.ErrLimit, Path: shown, Msg: "directory has more entries than the bound"}
	}
	return ents, nil
}
