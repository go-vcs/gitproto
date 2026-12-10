package gitproto

// This file's name sorts first in the package on purpose: go test runs the
// tests of a package in file-name order, so the assertions below run before
// any other test can crash on a GitRepo whose repository did not open. A
// crash elsewhere would hide what the guard is for; these say it.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// A GitRepo given only a directory opens it for the call: a repository that
// opens is read natively, and one that does not open, or no directory at all,
// is git's to judge (errUnsupported) -- never a crash on the repository that
// was not opened.
func TestRefsNativeOpensDir(t *testing.T) {
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	if g.Repo != nil {
		t.Fatal("layout returned an opened repository; this test needs a bare Dir")
	}
	if got, err := g.refsNative(context.Background(), false); err != nil || len(got) != 2 {
		t.Fatalf("opens: %+v %v, want HEAD and refs/heads/main", got, err)
	}
	for name, dir := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "none"),
		"empty":   "",
		"plain":   t.TempDir(),
	} {
		err := noPanic(func() error {
			_, err := (&GitRepo{Dir: dir}).refsNative(context.Background(), true)
			return err
		})
		if !errors.Is(err, errUnsupported) {
			t.Errorf("%s: %v, want errUnsupported", name, err)
		}
	}
}
