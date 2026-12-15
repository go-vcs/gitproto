//go:build unix

package nonblock

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestNotRegularUnreadableParent: a stat that fails for a reason other than
// absence is returned as is, never reported as "regular".
func TestNotRegularUnreadableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	parent := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(parent, "f")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o700) })
	if _, err := os.Stat(p); err == nil {
		t.Skip("directory permissions not enforced here")
	}
	mode, bad, err := NotRegular(p)
	if err == nil {
		t.Fatal("NotRegular(unreadable parent) returned no error")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v, want fs.ErrPermission", err)
	}
	if mode != 0 || bad {
		t.Errorf("got (%v, %v), want (0, false)", mode, bad)
	}
}
