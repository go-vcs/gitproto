package repo

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// Rows follow git's is_valid_win32_path (compat/mingw.c) and its t0060
// `is_valid_path` cases.
func TestValidWin32Path(t *testing.T) {
	for p, want := range map[string]bool{
		"":                 true,
		"gd":               true,
		"../gd":            true,
		`..\gd`:            true,
		"./x/../y":         true,
		"C:/repo/.git":     true,
		`C:\repo\.git`:     true,
		`\\host\share\x`:   true,
		"a.b":              true,
		".git":             true,
		"con.x/../y":       false,
		"auxiliary":        true,
		"COM0":             true,
		"COM":              true,
		"LPT":              true,
		"CONIN":            true,
		"CONINx":           true,
		"conx":             true,
		"nul x":            true,
		"a/b c":            true,
		"\x80\xff":         true,
		"../gd ":           false,
		"gd.":              false,
		"gd. ":             false,
		"x/gd /y":          false,
		"...":              false,
		" ":                false,
		". ":               false,
		"a:b":              true, // a drive prefix, skipped as git does
		"ab:c":             false,
		"1:x":              false, // not a drive letter: the colon stays
		"@:x":              false,
		"[:x":              false,
		"`:x":              false,
		"{:x":              false,
		"C:a:b":            false,
		"a<b":              false,
		"a>b":              false,
		`a"b`:              false,
		"a|b":              false,
		"a?b":              false,
		"a*b":              false,
		"a\tb":             false,
		"a\x00b":           false,
		"a\x1fb":           false,
		"NUL":              false,
		"nul":              false,
		"x/nul.txt":        false,
		"x/NuL  .txt":      false,
		"x/nul:stream":     false,
		"aux":              false,
		"prn/x":            false,
		"CON":              false,
		"conin$":           false,
		"CONOUT$":          false,
		"conout$.log":      false,
		"com1":             false,
		"COM9.x":           false,
		"lpt0":             false,
		"LPT9":             false,
		`x\lpt3 `:          false,
		"C:/x/CON":         false,
		"C:nul":            false,
		"\u212aelvin/aux":  false,
		"\u212aelvin/auxx": true,
	} {
		if got := validWin32Path(p); got != want {
			t.Errorf("validWin32Path(%q) = %v, want %v", p, got, want)
		}
	}
	// hasUpperPrefix's length guard: TestHasUpperPrefixGuard (a_guard_test.go).
	// The Kelvin sign must not fold into K: `\u212a` + "UX" is not AUX.
	if win32Reserved("\u212aux") {
		t.Error("Kelvin sign folded into a reserved name")
	}
}

// On Windows a drive-less rooted ceiling is anchored, not dropped; the device
// namespace and a bare `//host` are dropped; elsewhere only IsAbs decides.
func TestCeilingAbs(t *testing.T) {
	defer func(v bool, f func(string) (string, error)) { isWindows, anchorDrive = v, f }(isWindows, anchorDrive)
	isWindows = true
	// An absolute stand-in for the drive, on the platform running the test.
	anchored, err := filepath.Abs("/anchored")
	if err != nil {
		t.Fatal(err)
	}
	anchorDrive = func(p string) (string, error) { return anchored + filepath.FromSlash(p), nil }
	for e, want := range map[string]string{
		"":               "",
		"rel":            "",
		"/x":             anchored + string(filepath.Separator) + "x",
		"//?/C:/x":       "",
		"//./pipe/x":     "",
		"//host":         "",
		"//host/share/x": filepath.FromSlash("//host/share/x"),
	} {
		got, ok := ceilingAbs(e)
		if ok != (want != "") || got != want {
			t.Errorf("Windows ceilingAbs(%q) = %q, %v; want %q", e, got, ok, want)
		}
	}
	anchorDrive = func(string) (string, error) { return "", errors.New("no drive") }
	if _, ok := ceilingAbs("/x"); ok {
		t.Error("an entry that cannot be anchored is kept")
	}
	isWindows = false
	// Only the host's IsAbs decides: on a Windows host "/x" has no drive.
	for e, want := range map[string]bool{"": false, "rel": false, "/x": filepath.IsAbs("/x"), "//host": filepath.IsAbs("//host")} {
		if _, ok := ceilingAbs(e); ok != want {
			t.Errorf("ceilingAbs(%q) kept=%v", e, ok)
		}
	}
	// A dropped entry must not reach the list: cleaned, "" would be "." and
	// stop the walk at the working directory.
	for _, resolved := range []bool{true, false} {
		c := &opener{o: &Options{Ceilings: []string{"", "rel", "./x"}, CeilingsResolved: resolved}}
		if got := c.ceilings(); len(got) != 0 {
			t.Errorf("CeilingsResolved=%v: relative entries kept: %q", resolved, got)
		}
	}
}

// Under Confine a UNC or device path is refused before anything is resolved on
// disk unless it is on Confine's own volume, and a drive-relative path always.
func TestResolveHostileUnderConfine(t *testing.T) {
	defer func(v bool, f func(string) string) { isWindows, volumeName = v, f }(isWindows, volumeName)
	isWindows = true
	// Windows' volume rule, for the forms used here.
	volumeName = func(p string) string {
		p = strings.ReplaceAll(p, "/", `\`)
		if len(p) >= 2 && p[1] == ':' {
			return p[:2]
		}
		if !strings.HasPrefix(p, `\\`) {
			return ""
		}
		parts := strings.SplitN(p[2:], `\`, 3)
		if len(parts) < 2 {
			return ""
		}
		return `\\` + parts[0] + `\` + parts[1]
	}
	for _, c := range []struct {
		base, s string
		ok      bool
	}{
		{`\\host\share\repos`, "//host/share/repos/gd", true},
		{`\\host\share\repos`, "//HOST/Share/repos/gd", true},
		{`\\host\share\repos`, "//evil/share/repos/gd", false},
		{`\\host\share\repos`, "//host/other/gd", false},
		{`\\host\share\repos`, "//host/sharex/gd", false},
		{`\\kost\share`, "//\u212aost/share/gd", false},
		{`\\host\share\repos`, "//./pipe/x", false},
		// Windows applies `..` past the host in the device namespace.
		{`\\.\UNC\host\share\repos`, "//./UNC/host/share/../../evil/s/x", false},
		{`\\?\UNC\host\share\repos`, "//?/UNC/host/share/x", false},
		{`\??\UNC\host\share\repos`, `\??\UNC\host\share\x`, false},
		// No volume on either side is no match.
		{"", "//", false},
		{`C:\r`, "C:foo", false},
		{`C:\r`, "C:", false},
		{`C:\r`, "//host/share/x", false},
		{"", "//host/share/x", false},
	} {
		o := &opener{o: &Options{Confine: "confined"}, baseDir: c.base}
		got, err := o.resolve(`C:\r`, c.s)
		if c.ok {
			if err != nil || got != filepath.FromSlash(c.s) {
				t.Errorf("base %q: resolve(%q) = %q, %v", c.base, c.s, got, err)
			}
		} else if !errors.Is(err, ErrConfined) {
			t.Errorf("base %q: resolve(%q) = %q, %v; want ErrConfined", c.base, c.s, got, err)
		}
	}
}

// resolve refuses such a path on Windows whether or not Confine is set, and
// lets it through elsewhere (a name ending in a space is legal on Unix).
func TestResolveInvalidWin32Path(t *testing.T) {
	defer func(v bool) { isWindows = v }(isWindows)
	for _, confine := range []string{"", `C:\r`} {
		c := &opener{o: &Options{Confine: confine}}
		isWindows = true
		if _, err := c.resolve(`C:\r`, "../gd "); !errors.Is(err, ErrNotRepository) {
			t.Fatalf("Confine %q: got %v", confine, err)
		}
		if _, err := c.resolve(`C:\r`, "../gd"); err != nil {
			t.Fatalf("Confine %q: valid path refused: %v", confine, err)
		}
		isWindows = false
		if _, err := c.resolve("/r", "../gd "); err != nil {
			t.Fatalf("Confine %q, not Windows: %v", confine, err)
		}
	}
}
