//go:build unix

// The name sorts first on purpose: a guard removed by a mutation sweep that
// makes a later test panic must fail HERE, as a test of its own, before the
// panic of another test is attributed to it.

package repo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// noPanicRepo runs f and turns a panic into an error.
func noPanicRepo(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return f()
}

// msgOf returns the Msg of err's *Error, "" when err is not one.
func msgOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Msg
	}
	return ""
}

func TestFilesClosedNeverPanic(t *testing.T) {
	r, err := Open(minimal(t), Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	calls := map[string]func() error{
		"ReadFile": func() error { _, err := r.ReadFile("HEAD", 10); return err },
		"ReadDir":  func() error { _, err := r.ReadDir("refs", 10); return err },
		"Lstat":    func() error { _, err := r.Lstat("HEAD"); return err },
	}
	for n, f := range calls {
		err := noPanicRepo(f)
		if err == nil || strings.HasPrefix(err.Error(), "panic:") {
			t.Errorf("%s after Close: %v, want an error and no panic", n, err)
		}
	}
}

func TestRootForRepositoryItselfAllocatesNothing(t *testing.T) {
	r := openAt(t, minimal(t), Options{})
	if n := testing.AllocsPerRun(100, func() { _, _, _, _ = r.rootFor("", false) }); n != 0 {
		t.Errorf("rootFor(\"\") made %v allocations, want 0", n)
	}
}

func TestReadDirNegativeBoundRefusedBeforeReading(t *testing.T) {
	r := openAt(t, minimal(t), Options{})
	if _, err := r.ReadDir("refs", -1); msgOf(err) != "negative entry bound" {
		t.Errorf("ReadDir(-1): %v, want the negative-bound refusal", err)
	}
}

func TestMissingStaysUnclassified(t *testing.T) {
	r := openAt(t, minimal(t), Options{})
	_, lerr := r.Lstat("reftable")
	_, derr := r.ReadDir("refs/none", 5)
	for n, err := range map[string]error{"Lstat": lerr, "ReadDir": derr} {
		if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRepository) {
			t.Errorf("%s of a missing name: %v, want bare fs.ErrNotExist", n, err)
		}
	}
}

// undotted opens what sys.open is asked for without the "/." suffix, so a
// regular file reaches the checks that follow the open.
func undotted(t *testing.T) {
	t.Helper()
	old := sys
	t.Cleanup(func() { sys = old })
	sys.open = func(root *os.Root, name string) (*os.File, error) {
		return old.open(root, strings.TrimSuffix(name, string(filepath.Separator)+"."))
	}
}

func TestReadDirFstatErrorClassified(t *testing.T) {
	r := openAt(t, minimal(t), Options{})
	old := sys
	t.Cleanup(func() { sys = old })
	boom := errors.New("fstat failed")
	sys.fstat = func(*os.File) (fs.FileInfo, error) { return nil, boom }
	err := noPanicRepo(func() error { _, err := r.ReadDir("refs", 5); return err })
	if !errors.Is(err, ErrNotRepository) || !errors.Is(err, boom) {
		t.Errorf("ReadDir with a failing fstat: %v, want ErrNotRepository wrapping it", err)
	}
}

func TestReadDirOfAFileRefusedByItsMode(t *testing.T) {
	r := openAt(t, minimal(t), Options{})
	undotted(t)
	_, err := r.ReadDir("HEAD", 5)
	if !errors.Is(err, ErrNotRepository) || !strings.HasPrefix(msgOf(err), "not a directory") {
		t.Errorf("ReadDir of a regular file: %v, want the not-a-directory refusal", err)
	}
}

func TestReadDirListingErrorClassified(t *testing.T) {
	r := openAt(t, minimal(t), Options{})
	undotted(t)
	dir, err := os.Stat(r.GitDir)
	if err != nil {
		t.Fatal(err)
	}
	// The fstat says directory, the descriptor is a regular file: the listing
	// itself fails, and that failure must not be read as an empty directory.
	sys.fstat = func(*os.File) (fs.FileInfo, error) { return dir, nil }
	ents, err := r.ReadDir("HEAD", 5)
	if !errors.Is(err, ErrNotRepository) {
		t.Errorf("ReadDir whose listing fails: %v %v, want ErrNotRepository", ents, err)
	}
}
