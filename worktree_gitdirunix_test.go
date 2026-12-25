//go:build unix

package gitproto_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto"
)

// A submodule directory that cannot be opened is an error, not a clean check.
func TestWorktreeUnopenableSubmoduleDirIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	wt, _ := separateTop(t)
	sub := filepath.Join(wt, "sub")
	if err := os.Chmod(sub, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sub, 0o755) })
	if _, err := wtCheck(t, wt, gitproto.WorktreeOptions{}); err == nil {
		t.Fatal("a submodule directory without permissions was reported clean")
	}
}
