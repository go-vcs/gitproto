package commitgraph

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each step of readLimited's open is held by its own case: the stat before the
// open, the open, the stat of the handle and its type.
func TestReadLimitedOpenSteps(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A directory is refused before it is opened.
	if _, err := readLimited(dir, 10); err == nil || !strings.Contains(err.Error(), "refused unopened") {
		t.Errorf("a directory: err = %v, want a refusal before the open", err)
	}

	// A missing file stays a missing file, for the callers that test for it.
	if _, err := readLimited(filepath.Join(dir, "none"), 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: err = %v, want fs.ErrNotExist", err)
	}

	// A path that turns into something else between the stat and the open is
	// refused on the handle.
	old := precheck
	precheck = func(string) (fs.FileMode, bool, error) { return 0, false, nil }
	_, err := readLimited(dir, 10)
	precheck = old
	if err == nil || !strings.Contains(err.Error(), "after open") {
		t.Errorf("a swap after the stat: err = %v, want a refusal on the handle", err)
	}

	// A stat of the opened file that fails is a refusal, not a read.
	oldStat := statOpened
	// The stub also hands back a regular file's info, so that ignoring the error
	// would read the file and answer, not crash.
	statOpened = func(f *os.File) (fs.FileInfo, error) {
		fi, _ := f.Stat()
		return fi, errors.New("stat failed")
	}
	_, err = readLimited(file, 10)
	statOpened = oldStat
	if err == nil || !strings.Contains(err.Error(), "cannot stat") {
		t.Errorf("a failed stat: err = %v, want a refusal", err)
	}
}
