//go:build windows

package repo

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

var errNotDir = errors.New("not a directory")

type pinned []windows.Handle

func (p pinned) Close() error {
	for _, h := range p {
		windows.CloseHandle(h)
	}
	return nil
}

// walkDirs opens startPath and then each prefix below it with CreateFile and
// FILE_FLAG_OPEN_REPARSE_POINT|FILE_FLAG_BACKUP_SEMANTICS, so a symlink or
// junction is opened itself and not followed, and refuses a handle whose
// attributes carry FILE_ATTRIBUTE_REPARSE_POINT. The handles stay open (the
// returned Closer) with a share mode that omits FILE_SHARE_DELETE: a held
// directory cannot be renamed or replaced meanwhile. start is unused. This
// code is INFERRED from the CreateFile documentation: it was vetted, never run.
func walkDirs(_ *os.Root, startPath string, comps []string, hook func(string)) ([]fs.FileInfo, io.Closer, error) {
	var held pinned
	open := func(p string) (fs.FileInfo, error) {
		u, err := windows.UTF16PtrFromString(p)
		if err != nil {
			return nil, failWrap(ErrNotRepository, p, err)
		}
		h, err := windows.CreateFile(u, windows.FILE_READ_ATTRIBUTES|windows.FILE_LIST_DIRECTORY,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			return nil, classify(&fs.PathError{Op: "CreateFile", Path: p, Err: err}, p)
		}
		held = append(held, h)
		var bi windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &bi); err != nil {
			return nil, classify(&fs.PathError{Op: "GetFileInformationByHandle", Path: p, Err: err}, p)
		}
		if bi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return nil, fail(ErrUnsupported, p, "NoHops: the path is, or lies under, a symlink or junction")
		}
		if bi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return nil, errNotDir
		}
		return os.Stat(p)
	}
	fi, err := open(startPath)
	if err != nil {
		held.Close()
		return nil, nil, err
	}
	infos := []fs.FileInfo{fi}
	p := startPath
	for i, name := range comps {
		p = filepath.Join(p, name)
		if hook != nil {
			hook(p)
		}
		if fi, err = open(p); err == errNotDir && i == len(comps)-1 {
			// A regular file last (a gitfile, refused later): not a link.
			break
		} else if err == errNotDir {
			held.Close()
			return nil, nil, fail(ErrNotRepository, p, "not a directory")
		} else if err != nil {
			held.Close()
			return nil, nil, err
		}
		infos = append(infos, fi)
	}
	return infos, held, nil
}
