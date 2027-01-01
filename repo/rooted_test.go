package repo

import (
	"path/filepath"
	"testing"
)

// On Windows git takes a path rooted on no drive as absolute (is_absolute_path):
// it lands on the drive of the directory it was read in, never under it, and
// keeps its `..` for the resolution on disk.
func TestResolveRootedOnNoDrive(t *testing.T) {
	defer func(v bool, f func(string) string) { isWindows, volumeName = v, f }(isWindows, volumeName)
	isWindows = true
	volumeName = func(p string) string {
		if len(p) >= 2 && p[1] == ':' {
			return p[:2]
		}
		return ""
	}
	sep := string(filepath.Separator)
	for _, confine := range []string{"", `D:\r`} {
		c := &opener{o: &Options{Confine: confine}}
		for s, want := range map[string]string{
			"/g/x":    "D:" + filepath.FromSlash("/g/x"),
			`\g\x`:    "D:" + filepath.FromSlash(`\g\x`),
			"/g/x/..": "D:" + filepath.FromSlash("/g/x/.."),
			"g/x":     `D:\r` + sep + filepath.FromSlash("g/x"),
		} {
			if got, err := c.resolve(`D:\r`, s); err != nil || got != want {
				t.Errorf("Confine %q: resolve(%q) = %q, %v; want %q", confine, s, got, err, want)
			}
		}
	}
	// Elsewhere a backslash is a byte of a name.
	isWindows = false
	c := &opener{o: &Options{}}
	if got, err := c.resolve("/r", `\g\x`); err != nil || got != "/r"+sep+`\g\x` {
		t.Errorf(`not Windows: resolve(\g\x) = %q, %v`, got, err)
	}
}
