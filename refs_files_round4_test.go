package gitproto

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// noPanic runs f and turns a panic into an error, so that a guard whose
// removal crashes the code after it fails this test by an assertion.
func noPanic(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panicked: %v", p)
		}
	}()
	return f()
}

// A directory that does not open, or no directory at all, is git's to judge:
// errUnsupported, never a crash on the repository that was not opened.
func TestUnopenableDirIsUnsupported(t *testing.T) {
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

// A reftable directory beside a plain "files" config is not read natively;
// the same repository without it is.
func TestReftableDirectoryIsNotRead(t *testing.T) {
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	if got, err := native(t, g); err != nil || len(got) != 2 {
		t.Fatalf("without reftable/: %+v %v", got, err)
	}
	if err := os.Mkdir(filepath.Join(g.Dir, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := native(t, g); !errors.Is(err, errUnsupported) {
		t.Fatalf("with reftable/: %+v %v, want errUnsupported", got, err)
	}
}

// HEAD removed after the repository was opened is "not a repository this
// reader knows" (errUnsupported), not a missing-file error passed up.
func TestHeadRemovedAfterOpen(t *testing.T) {
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	r := openRepo(t, g.Dir)
	ng := NewGitRepo(r)
	ng.Git = g.Git
	if got, err := native(t, ng); err != nil || len(got) != 2 {
		t.Fatalf("with HEAD: %+v %v", got, err)
	}
	if err := os.Remove(filepath.Join(g.Dir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got, err := native(t, ng); !errors.Is(err, errUnsupported) {
		t.Fatalf("HEAD gone: %+v %v, want errUnsupported", got, err)
	}
}

// A linked worktree whose own refs/bisect/ directory is shadowed in the common
// directory by a shared refs/bisect file: the worktree directory is walked, and
// what that walk refuses is refused, not dropped.
func TestShadowedWorktreeDirRefusalIsReturned(t *testing.T) {
	linked := func(own string) *GitRepo {
		g := layout(t, map[string]string{
			"refs/heads/main": oidA + "\n",
			"refs/bisect":     oidA + "\n", // shared, a file
		})
		w := filepath.Join(g.Dir, "worktrees", "w")
		for k, v := range map[string]string{
			"HEAD":                               "ref: refs/heads/main\n",
			"commondir":                          "../..\n",
			filepath.Join("refs", "bisect", own): oidA + "\n",
		} {
			p := filepath.Join(w, k)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		r := openRepo(t, w)
		if !r.Linked {
			t.Fatalf("%s: not opened as a linked worktree", w)
		}
		ng := NewGitRepo(r)
		ng.Git = g.Git
		return ng
	}
	// No peel: refs/bisect/ is outside refs/heads/, and peeling would ask git.
	got, err := linked("bad").refsNative(context.Background(), false)
	if err != nil {
		t.Fatalf("valid name: %v", err)
	}
	seen := map[string]bool{}
	for _, x := range got {
		seen[x.Name] = true
	}
	if !seen["refs/bisect"] || !seen["refs/bisect/bad"] {
		t.Fatalf("valid name: %+v", got)
	}
	if got, err := linked("x~y").refsNative(context.Background(), false);!errors.Is(err, errUnsupported) {
		t.Fatalf("invalid name in the worktree's refs/bisect/: %+v %v, want errUnsupported", got, err)
	}
}
