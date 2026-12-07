package repo

import (
	"errors"
	"io/fs"
	"math"
	"path/filepath"
	"testing"
)

// These tests hold guards whose removal dereferences nil or indexes out of
// range. Each call
// goes through noPanic, so a removed guard is a failed assertion in this
// test rather than a crash of the whole test binary.
//
// The file is named a_guard_test.go on purpose: go test runs the tests in
// source order, with files sorted by name, so these assertions run before
// any other test can reach the same nil dereference unprotected and crash
// the binary first (Open is called with no budget by most tests).

// noPanic runs f and turns a panic into a test failure.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("%s panicked: %v", what, p)
		}
	}()
	f()
}

// The start directory resolves but cannot be stat-ed: ErrNotRepository that
// wraps the stat error, and no Repository.
func TestDiscoverGuardStatOfStart(t *testing.T) {
	w := real(t, t.TempDir())
	handRepo(t, w)
	start := mkdir(t, filepath.Join(w, "s"))
	boom := errors.New("boom")
	st := sys.statPath
	defer func() { sys.statPath = st }()
	sys.statPath = func(p string) (fs.FileInfo, error) {
		if p == start {
			return nil, boom
		}
		return st(p)
	}
	var (
		r   *Repository
		err error
	)
	noPanic(t, "Discover with a failing stat of start", func() { r, err = Discover(start, Options{}) })
	if r != nil {
		r.Close()
		t.Fatalf("got a repository %+v", r)
	}
	if !errors.Is(err, ErrNotRepository) || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want ErrNotRepository wrapping %v", err, boom)
	}
}

// A walk that finds a bare repository not named .git under BareExplicit: the
// candidate's ErrBare is returned as is, with no Repository; under BareAll the
// same directory opens with InsideGitDir set.
func TestDiscoverGuardBareCandidate(t *testing.T) {
	b := real(t, t.TempDir())
	write(t, filepath.Join(b, "HEAD"), "ref: refs/heads/main\n")
	mkdir(t, filepath.Join(b, "refs"))
	mkdir(t, filepath.Join(b, "objects"))
	start := mkdir(t, filepath.Join(b, "refs", "heads"))
	ceil := []string{filepath.Dir(b)}

	var (
		r   *Repository
		err error
	)
	noPanic(t, "Discover of a bare candidate (BareExplicit)", func() {
		r, err = Discover(start, Options{Ceilings: ceil, Bare: BareExplicit})
	})
	if r != nil {
		r.Close()
		t.Fatalf("BareExplicit: got a repository %+v", r)
	}
	if !errors.Is(err, ErrBare) {
		t.Fatalf("BareExplicit: err = %v, want ErrBare", err)
	}

	noPanic(t, "Discover of a bare candidate (BareAll)", func() {
		r, err = Discover(start, Options{Ceilings: ceil, Bare: BareAll})
	})
	if err != nil {
		t.Fatalf("BareAll: %v", err)
	}
	defer r.Close()
	if r.GitDir != b || !r.InsideGitDir {
		t.Fatalf("BareAll: %+v", r)
	}
}

// A name shorter than the reserved word it is compared with answers false
// instead of indexing past its end (every empty path component goes through
// it, so TestValidWin32Path would crash first).
func TestHasUpperPrefixGuard(t *testing.T) {
	for _, c := range []struct {
		s, upper string
		want     bool
	}{
		{"", "AUX", false},
		{"AU", "AUX", false},
		{"au", "AUX", false},
		{"AUX", "AUX", true},
		{"aUxx", "AUX", true},
		{"AUY", "AUX", false},
	} {
		var got bool
		noPanic(t, "hasUpperPrefix("+c.s+", "+c.upper+")", func() { got = hasUpperPrefix(c.s, c.upper) })
		if got != c.want {
			t.Errorf("hasUpperPrefix(%q, %q) = %v", c.s, c.upper, got)
		}
	}
}

// Outside Discover there is no budget: charge is a no-op whatever n is; with
// a budget it takes n and refuses past zero.
func TestChargeWithoutBudget(t *testing.T) {
	c := &opener{o: &Options{}}
	var err error
	noPanic(t, "charge without a budget", func() { err = c.charge("x", math.MaxInt) })
	if err != nil {
		t.Fatalf("charge without a budget: %v", err)
	}

	budget := int64(10)
	c.o.cfgBudget = &budget
	if err := c.charge("x", 10); err != nil || budget != 0 {
		t.Fatalf("charge 10 of 10: err %v, left %d", err, budget)
	}
	if err := c.charge("x", 1); err == nil {
		t.Fatal("charge past the budget: no error")
	}
}
