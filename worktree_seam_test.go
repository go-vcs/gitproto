// SPDX-License-Identifier: BSD-3-Clause

package gitproto_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"runtime"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/objects"
)

// The I/O error paths of the work-tree check cannot be reached with a real file
// system without a race or a hardware fault. Each test makes one call fail
// through the seam and asserts that the failure comes back as an error carrying
// its cause: a check that turned it into "clean" or into a difference would
// answer wrongly about a tree it could not read.

var errSeam = errors.New("seam: injected failure")

func TestWorktreeIOFailuresAreErrors(t *testing.T) {
	t.Run("a tree that does not decode", func(t *testing.T) {
		dir := wtRepo(t)
		gitproto.SeamDecodeTree(t, func([]byte) (*objects.TreeObject, error) { return nil, errSeam })
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "injected failure")
		wantErr(t, err, "tree ")
	})
	// objects.DecodeTree refuses such a mode today; a decoder that let one
	// through must not have the path silently left out of the comparison.
	t.Run("a decoded entry of a kind no checkout has", func(t *testing.T) {
		dir := wtRepo(t)
		gitproto.SeamDecodeTree(t, func([]byte) (*objects.TreeObject, error) {
			return &objects.TreeObject{Entries: []objects.Entry{{Mode: 0o10644, Name: "fifo"}}}, nil
		})
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, `"fifo" has mode 10644`)
	})
	t.Run("a parent that cannot be looked up", func(t *testing.T) {
		dir := wtRepo(t)
		gitproto.SeamLstat(t, func(r *os.Root, p string) (fs.FileInfo, error) {
			if p == "sub" {
				return nil, errSeam
			}
			return r.Lstat(p)
		})
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "worktree: ")
		wantErr(t, err, "injected failure")
	})
	t.Run("a symlink that cannot be read", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		dir := wtRepo(t)
		gitproto.SeamReadlink(t, func(*os.Root, string) (string, error) { return "", errSeam })
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "worktree: ")
		wantErr(t, err, "injected failure")
	})
	t.Run("a symlink target that cannot be hashed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		dir := wtRepo(t)
		gitproto.SeamComputeHash(t, func(objects.Algo, objects.Type, []byte) (objects.ID, error) {
			return objects.ID{}, errSeam
		})
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "injected failure")
	})
	t.Run("an open file that cannot be statted", func(t *testing.T) {
		dir := wtRepo(t)
		gitproto.SeamStatFile(t, func(*os.File) (fs.FileInfo, error) { return nil, errSeam })
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "worktree: ")
		wantErr(t, err, "injected failure")
	})
	t.Run("a hasher that cannot be made", func(t *testing.T) {
		dir := wtRepo(t)
		gitproto.SeamNewHasher(t, func(objects.Algo, objects.Type, int64) (*objects.Hasher, error) {
			return nil, errSeam
		})
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "injected failure")
	})
	t.Run("a file that gives fewer bytes than it reported", func(t *testing.T) {
		dir := wtRepo(t)
		gitproto.SeamBody(t, func(r io.Reader) io.Reader { return io.LimitReader(r, 1) })
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "any more")
	})
	t.Run("a submodule directory that cannot be listed", func(t *testing.T) {
		dir := gitlinkRepo(t)
		subFile(t, dir)
		gitproto.SeamReadNames(t, func(*os.File, int) ([]string, error) { return nil, errSeam })
		_, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		wantErr(t, err, "worktree: ")
		wantErr(t, err, "injected failure")
	})
	t.Run("a submodule directory read to its end is empty, not an error", func(t *testing.T) {
		dir := gitlinkRepo(t)
		subFile(t, dir)
		gitproto.SeamReadNames(t, func(*os.File, int) ([]string, error) { return nil, io.EOF })
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
		if err != nil || !st.Clean() {
			t.Fatalf("%v %+v", err, st)
		}
	})
}
