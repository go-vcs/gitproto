//go:build unix

package gitproto

import (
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
	if got, err := readCommonDir(dir); err == nil {
		t.Fatalf("readCommonDir on an unreadable file = %q, nil; want an error", got)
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
	if err := validateHeadRef(p); err == nil {
		t.Fatal("validateHeadRef on an unreadable HEAD = nil; want an error")
	}
}
