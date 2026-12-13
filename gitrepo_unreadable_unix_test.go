//go:build unix

package gitproto

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// An unreadable commondir or HEAD must be an error, not an empty answer.
func TestReadCommonDirUnreadableFileRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads mode 000 files")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "commondir")
	if err := os.WriteFile(p, []byte("../x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	got, err := readCommonDir(dir)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("readCommonDir on an unreadable file = %q, %v; want the open error", got, err)
	}
}

var errSeam = errors.New("seam read failure")

func TestReadCommonDirReadErrorRefuses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte("..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := readAllFn
	readAllFn = func(io.Reader) ([]byte, error) { return nil, errSeam }
	t.Cleanup(func() { readAllFn = old })
	if got, err := readCommonDir(dir); !errors.Is(err, errSeam) {
		t.Fatalf("readCommonDir = %q, %v; want the read error", got, err)
	}
}

func TestValidateHeadRefReadErrorRefuses(t *testing.T) {
	p := filepath.Join(t.TempDir(), "HEAD")
	if err := os.WriteFile(p, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := readFullFn
	readFullFn = func(io.Reader, []byte) (int, error) { return 0, errSeam }
	t.Cleanup(func() { readFullFn = old })
	if err := validateHeadRef(p); !errors.Is(err, errSeam) {
		t.Fatalf("validateHeadRef = %v; want the read error", err)
	}
}

func TestValidateHeadRefReadlinkErrorRefuses(t *testing.T) {
	p := filepath.Join(t.TempDir(), "HEAD")
	if err := os.Symlink("refs/heads/main", p); err != nil {
		t.Fatal(err)
	}
	old := readlinkFn
	readlinkFn = func(string) (string, error) { return "", errSeam }
	t.Cleanup(func() { readlinkFn = old })
	if err := validateHeadRef(p); !errors.Is(err, errSeam) {
		t.Fatalf("validateHeadRef = %v; want the readlink error", err)
	}
}

func TestValidateHeadRefUnreadableFileRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads mode 000 files")
	}
	p := filepath.Join(t.TempDir(), "HEAD")
	if err := os.WriteFile(p, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	if err := validateHeadRef(p); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("validateHeadRef on an unreadable HEAD = %v; want the open error", err)
	}
}
