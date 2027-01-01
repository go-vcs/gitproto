// SPDX-License-Identifier: BSD-3-Clause

package gitproto_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-vcs/gitproto"
)

// A file is judged on the handle it was opened as, not on the lstat that chose
// the branch. The mode is changed between the lstat and the fstat, which keeps
// the file's identity: the answer must follow the handle.
func TestWorktreeModeIsJudgedOnTheOpenHandle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no executable bit")
	}
	for _, c := range []struct {
		name string
		file string
		mode os.FileMode
	}{
		{"made executable after the lstat", "a.txt", 0o755},
		{"made plain after the lstat", "run.sh", 0o644},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := wtRepo(t)
			done := false
			gitproto.SeamStatFile(t, func(f *os.File) (fs.FileInfo, error) {
				if filepath.Base(f.Name()) == c.file && !done {
					done = true
					if err := os.Chmod(filepath.Join(dir, c.file), c.mode); err != nil {
						t.Error(err)
					}
				}
				return f.Stat()
			})
			st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
			wantKinds(t, st, err, map[string]gitproto.DiffKind{c.file: gitproto.DiffModified})
		})
	}
}
