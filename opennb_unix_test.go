//go:build unix

package gitproto

import (
	"bytes"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// swapTo makes every open in the package open target instead of the path asked
// for: what a file replaced between the stat and the open looks like.
func swapTo(t *testing.T, target string) {
	t.Helper()
	openFn = func(string) (*os.File, error) { return openNonblock(target) }
	t.Cleanup(func() { openFn = openNonblock })
}

func mkfifo(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(p, 0o600); err != nil {
		t.Skipf("no mkfifo: %v", err)
	}
	return p
}

func bigFile(t *testing.T, n int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), n), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// within fails the test if f does not return soon: a blocking open hangs.
func within(t *testing.T, f func() error) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- f() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("blocked on a FIFO")
		return nil
	}
}

func TestOpenRegularRefusesFifoWithoutBlocking(t *testing.T) {
	err := within(t, func() error {
		f, err := openRegular(mkfifo(t), 4096)
		if f != nil {
			f.Close()
		}
		return err
	})
	if !errors.Is(err, errNotRegular) {
		t.Fatalf("got %v, want errNotRegular", err)
	}
}

func TestOpenRegularRefusesLargeFile(t *testing.T) {
	f, err := openRegular(bigFile(t, 4097), 4096)
	if f != nil {
		f.Close()
	}
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("got %v, want errTooLarge", err)
	}
	f, err = openRegular(bigFile(t, 4096), 4096)
	if err != nil {
		t.Fatalf("a file of exactly the limit: %v", err)
	}
	f.Close()
}

// A handle whose fstat fails is refused with that error, not judged regular.
func TestOpenRegularFstatFailure(t *testing.T) {
	openFn = func(p string) (*os.File, error) {
		f, err := openNonblock(p)
		if err == nil {
			f.Close()
		}
		return f, err
	}
	t.Cleanup(func() { openFn = openNonblock })
	var f *os.File
	var err error
	func() {
		// Without the guard the nil FileInfo is dereferenced: report it as a
		// failed assertion, not a crash that hides the other results.
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("openRegular went on after a failed fstat: %v", r)
			}
		}()
		f, err = openRegular(bigFile(t, 1), 4096)
	}()
	if f != nil {
		t.Fatal("a handle that cannot be stat'ed was returned")
	}
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("got %v, want the fstat error", err)
	}
}

func TestOpenRegularMissingFile(t *testing.T) {
	if _, err := openRegular(filepath.Join(t.TempDir(), "nope"), 10); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v", err)
	}
}

func TestCommondirSwappedForFifoAfterStatDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte("..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	swapTo(t, mkfifo(t))
	err := within(t, func() error { _, err := readCommonDir(dir); return err })
	if !errors.Is(err, errNotRegular) {
		t.Fatalf("got %v, want errNotRegular", err)
	}
}

func TestCommondirGrownAfterStatIsRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte("..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	swapTo(t, bigFile(t, 5000))
	_, err := readCommonDir(dir)
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("got %v, want errTooLarge", err)
	}
}

func TestHeadSwappedForFifoAfterLstatDoesNotBlock(t *testing.T) {
	head := filepath.Join(t.TempDir(), "HEAD")
	if err := os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	swapTo(t, mkfifo(t))
	err := within(t, func() error { return validateHeadRef(head) })
	if !errors.Is(err, errNotRegular) {
		t.Fatalf("got %v, want errNotRegular", err)
	}
}

// A HEAD that is a FIFO from the start is refused by the precise check, with
// its own message, before any open (the swapped case above reaches openRegular).
func TestHeadThatIsAFifoIsRefusedByTheStatCheck(t *testing.T) {
	err := within(t, func() error { return validateHeadRef(mkfifo(t)) })
	if err == nil || err.Error() != "HEAD is not a regular file" {
		t.Fatalf("got %v, want \"HEAD is not a regular file\"", err)
	}
}

func TestAlternatesSwappedAfterStatIsRefused(t *testing.T) {
	for name, target := range map[string]func(*testing.T) string{
		"fifo": mkfifo,
		"big":  func(t *testing.T) string { return bigFile(t, maxAlternatesBytes+1) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			g := gitDirAt(t, filepath.Join(root, "main"))
			writeAlt(t, filepath.Join(g.Dir, "objects"), "")
			swapTo(t, target(t))
			err := within(t, g.checkAlternates)
			if err == nil || !(errors.Is(err, errNotRegular) || errors.Is(err, errTooLarge)) {
				t.Fatalf("got %v, want a refusal", err)
			}
		})
	}
}

func TestReadAlternatesLimitIsExact(t *testing.T) {
	if _, err := readAlternates(bytes.NewReader(bytes.Repeat([]byte("a"), maxAlternatesBytes))); err != nil {
		t.Fatalf("exactly the limit: %v", err)
	}
	if _, err := readAlternates(bytes.NewReader(bytes.Repeat([]byte("a"), maxAlternatesBytes+1))); err == nil {
		t.Fatal("one byte over the limit was accepted")
	}
}
