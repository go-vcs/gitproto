package nonblock

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestNotRegular(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "reg")
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		path string
		want bool
	}{
		{"regular file", reg, false},
		{"directory", dir, true},
	} {
		mode, bad, err := NotRegular(c.path)
		if err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
		if bad != c.want {
			t.Errorf("%s: NotRegular = (%v, %v), want bad=%v", c.name, mode, bad, c.want)
		}
	}
}

// TestNotRegularMissing: a path that cannot be stat'ed fails closed with the
// stat error, which still matches fs.ErrNotExist.
func TestNotRegularMissing(t *testing.T) {
	mode, bad, err := NotRegular(filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Fatal("NotRegular(missing) returned no error: the caller would open it")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
	if mode != 0 || bad {
		t.Errorf("NotRegular(missing) = (%v, %v), want (0, false)", mode, bad)
	}
}
