// SPDX-License-Identifier: BSD-3-Clause

package gitproto

import (
	"io"
	"io/fs"
	"os"
	"testing"

	"github.com/go-vcs/gitproto/objects"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/repo"
)

// The setters below replace one call of the work-tree check by a test, and put
// the real one back when the test ends. A test that uses one must not run in
// parallel with another that reads the same call.

func SeamDecodeTree(t *testing.T, f func([]byte) (*objects.TreeObject, error)) {
	t.Helper()
	old := wtSeam.decodeTree
	wtSeam.decodeTree = f
	t.Cleanup(func() { wtSeam.decodeTree = old })
}

func SeamIdxBytes(t *testing.T, f func(*odb.Store) int64) {
	t.Helper()
	old := wtSeam.idxBytes
	wtSeam.idxBytes = f
	t.Cleanup(func() { wtSeam.idxBytes = old })
}

func SeamLstat(t *testing.T, f func(*os.Root, string) (fs.FileInfo, error)) {
	t.Helper()
	old := wtSeam.lstat
	wtSeam.lstat = f
	t.Cleanup(func() { wtSeam.lstat = old })
}

func SeamReadlink(t *testing.T, f func(*os.Root, string) (string, error)) {
	t.Helper()
	old := wtSeam.readlink
	wtSeam.readlink = f
	t.Cleanup(func() { wtSeam.readlink = old })
}

func SeamComputeHash(t *testing.T, f func(objects.Algo, objects.Type, []byte) (objects.ID, error)) {
	t.Helper()
	old := wtSeam.computeHash
	wtSeam.computeHash = f
	t.Cleanup(func() { wtSeam.computeHash = old })
}

func SeamStatFile(t *testing.T, f func(*os.File) (fs.FileInfo, error)) {
	t.Helper()
	old := wtSeam.statFile
	wtSeam.statFile = f
	t.Cleanup(func() { wtSeam.statFile = old })
}

func SeamNewHasher(t *testing.T, f func(objects.Algo, objects.Type, int64) (*objects.Hasher, error)) {
	t.Helper()
	old := wtSeam.newHasher
	wtSeam.newHasher = f
	t.Cleanup(func() { wtSeam.newHasher = old })
}

func SeamBody(t *testing.T, f func(io.Reader) io.Reader) {
	t.Helper()
	old := wtSeam.body
	wtSeam.body = f
	t.Cleanup(func() { wtSeam.body = old })
}

func SeamOpenRepo(t *testing.T, f func(string, repo.Options) (*repo.Repository, error)) {
	t.Helper()
	old := wtSeam.openRepo
	wtSeam.openRepo = f
	t.Cleanup(func() { wtSeam.openRepo = old })
}

// OpenSubmodule runs the opening step of a submodule check on p.
func OpenSubmodule(t *testing.T, r *repo.Repository, opt WorktreeOptions, p string) error {
	defer failOnPanic(t)
	root, err := os.OpenRoot(r.WorkTree)
	if err != nil {
		return err
	}
	defer root.Close()
	c := &wtCheck{r: r, root: root, opt: opt.withDefaults()}
	sub, sroot, err := c.openSubmodule(p)
	if err == nil {
		sub.Close()
		sroot.Close()
	}
	return err
}

// OpenSubmoduleOfMissingTop calls openSubmodule for a repository whose work
// tree does not exist (rootDir stands for the root that was opened earlier).
func OpenSubmoduleOfMissingTop(t *testing.T, rootDir, missing string, p string) error {
	defer failOnPanic(t)
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer root.Close()
	c := &wtCheck{r: &repo.Repository{WorkTree: missing}, root: root, opt: WorktreeOptions{}.withDefaults()}
	sub, sroot, err := c.openSubmodule(p)
	if err == nil {
		sub.Close()
		sroot.Close()
	}
	return err
}

// failOnPanic turns a panic into a failed assertion (see safeCheck).
func failOnPanic(t *testing.T) {
	t.Helper()
	if p := recover(); p != nil {
		t.Fatalf("panicked instead of answering: %v", p)
	}
}

func SeamOpenRoot(t *testing.T, f func(*os.Root, string) (*os.Root, error)) {
	t.Helper()
	old := wtSeam.openRoot
	wtSeam.openRoot = f
	t.Cleanup(func() { wtSeam.openRoot = old })
}

// OpenSubmoduleOfMissingGitDir calls openSubmodule for a repository whose git
// directory does not exist, over a work tree that does.
func OpenSubmoduleOfMissingGitDir(t *testing.T, workTree, missing string, p string) error {
	defer failOnPanic(t)
	root, err := os.OpenRoot(workTree)
	if err != nil {
		return err
	}
	defer root.Close()
	c := &wtCheck{r: &repo.Repository{WorkTree: workTree, GitDir: missing}, root: root, opt: WorktreeOptions{}.withDefaults()}
	sub, sroot, err := c.openSubmodule(p)
	if err == nil {
		sub.Close()
		sroot.Close()
	}
	return err
}

func SeamReadDir(t *testing.T, f func(*os.File, int) ([]fs.DirEntry, error)) {
	t.Helper()
	old := wtSeam.readDir
	wtSeam.readDir = f
	t.Cleanup(func() { wtSeam.readDir = old })
}

func SeamReadNames(t *testing.T, f func(*os.File, int) ([]string, error)) {
	t.Helper()
	old := wtSeam.readNames
	wtSeam.readNames = f
	t.Cleanup(func() { wtSeam.readNames = old })
}
