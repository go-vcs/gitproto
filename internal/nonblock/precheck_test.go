package nonblock

import (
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
		// A path that cannot be stat'ed is left to the open to report.
		{"missing", filepath.Join(dir, "missing"), false},
	} {
		mode, bad := NotRegular(c.path)
		if bad != c.want {
			t.Errorf("%s: NotRegular = (%v, %v), want bad=%v", c.name, mode, bad, c.want)
		}
	}
	if _, bad := NotRegular(filepath.Join(dir, "missing")); bad {
		t.Error("a missing path must not be reported as non-regular")
	}
}
