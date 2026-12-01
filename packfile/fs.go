package packfile

import (
	"io"
	"os"
)

// packFile is what the indexer needs of its scratch files. *os.File is the
// only implementation in production; a test replaces openTemp and rename to
// make the k-th operation fail, which is how every I/O refusal is exercised.
type packFile interface {
	io.Writer
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Close() error
	Stat() (os.FileInfo, error)
	Name() string
}

var (
	openTemp = func(dir, pattern string) (packFile, error) {
		f, err := os.CreateTemp(dir, pattern)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	openPack = func(path string) (packFile, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	rename = os.Rename
)
