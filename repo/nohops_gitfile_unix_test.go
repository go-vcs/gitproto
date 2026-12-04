//go:build unix

package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A directory is there when the walk passes; a gitfile naming ".." is renamed
// over it before the entry is read. NoHops must never follow it, whatever the
// walk saw, confined or not.
func TestNoHopsGitfileSwappedAfterWalk(t *testing.T) {
	for _, target := range []string{"..", "."} {
		for _, confine := range []bool{true, false} {
			t.Run(target+"/confine="+map[bool]string{true: "true", false: "false"}[confine], func(t *testing.T) {
				root := twoTenants(t)
				gd := filepath.Join(root, "a", "r.git")
				opts := Options{SkipOwnership: true, NoHops: true}
				if confine {
					opts.Confine = root
				}
				defer func(f func(*os.Root, string) (fs.FileInfo, error)) { sys.lstat = f }(sys.lstat)
				real := sys.lstat
				done := false
				sys.lstat = func(b *os.Root, n string) (fs.FileInfo, error) {
					if !done && n == "r.git" {
						done = true
						// The walk saw a directory; swap before the entry is read.
						if err := os.Rename(gd, gd+".orig"); err != nil {
							t.Error(err)
						}
						write(t, gd, "gitdir: "+target+"\n")
					}
					return real(b, n)
				}
				r, err := Open(gd, opts)
				if err == nil {
					r.Close()
					t.Fatal("a gitfile was followed under NoHops")
				}
				if !done {
					t.Fatal("the hook never ran")
				}
				if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "gitfile") {
					t.Fatalf("got %v, want the gitfile refusal", err)
				}
			})
		}
	}
}
