package gitproto

import (
	"path/filepath"
	"testing"
)

// On Windows git takes a path rooted on no drive as absolute: it lands on the
// drive, never under the directory holding the gitfile.
func TestParseGitfileRootedOnNoDrive(t *testing.T) {
	defer func(w bool, v func(string) string) { gitfileWindows, gitfileVolume = w, v }(gitfileWindows, gitfileVolume)
	dir := filepath.FromSlash("/w/sub")
	gitfileWindows = true
	gitfileVolume = func(p string) string {
		if p != dir {
			t.Errorf("volume asked of %q, not of the gitfile's directory", p)
		}
		return "C:"
	}
	for in, want := range map[string]string{
		"/g/x":    filepath.Clean("C:/g/x"),
		`\g\x`:    filepath.Clean(`C:\g\x`),
		"x":       filepath.Join(dir, "x"),
		"//h/s/x": filepath.Clean("//h/s/x"),
	} {
		if got, err := parseGitfile([]byte("gitdir: "+in+"\n"), dir); err != nil || got != want {
			t.Errorf("Windows parseGitfile(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// Elsewhere a backslash is a byte of a name.
	gitfileWindows = false
	if got, err := parseGitfile([]byte(`gitdir: \g\x`), dir); err != nil || got != filepath.Join(dir, `\g\x`) {
		t.Errorf(`not Windows: parseGitfile(\g\x) = %q, %v`, got, err)
	}
}
