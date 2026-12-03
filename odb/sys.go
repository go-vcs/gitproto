package odb

import (
	"io"
	"io/fs"
	"os"
)

// sys holds the file-system calls whose failure a test cannot provoke by
// building a directory: a file that opens but cannot be stat'ed, a read that
// fails half-way, an object that vanishes between the Lstat and the open. It is
// a variable only so that a test can replace one call and restore it.
var sys = struct {
	open    func(name string) (*os.File, error)
	stat    func(f *os.File) (fs.FileInfo, error)
	readAt  func(f *os.File, b []byte, off int64) (int, error)
	readAll func(r io.Reader) ([]byte, error)
}{
	open:    os.Open,
	stat:    func(f *os.File) (fs.FileInfo, error) { return f.Stat() },
	readAt:  func(f *os.File, b []byte, off int64) (int, error) { return f.ReadAt(b, off) },
	readAll: io.ReadAll,
}
