package repo

// validWin32Path is git's is_valid_win32_path (compat/mingw.c), which
// git for Windows applies to every path it opens while core.protectNTFS is on
// (the default). Win32 strips a trailing space or period from a name, so
// `gitdir: ../gd ` would open `gd`; git refuses such a path, and so do we.
//
// A path is refused when one of its components (split at `/` and `\`, after a
// drive prefix `X:`):
//   - ends with a space or a period, except `.` and `..`;
//   - holds a byte below 0x20 or one of `:<>"|?*`;
//   - is a reserved device name (AUX, CON, CONIN$, CONOUT$, COM1-COM9,
//     LPT0-LPT9, NUL, PRN, any case), alone or followed by spaces and then the
//     end, a period or a colon.
//
// git lets a whole path of exactly `NUL` through when it opens an existing
// file; this port refuses it, which only turns the null device into an error.
func validWin32Path(p string) bool {
	if len(p) >= 2 && p[1] == ':' && asciiLetter(p[0]) {
		p = p[2:]
	}
	start := 0
	for i := 0; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' && p[i] != '\\' {
			continue
		}
		if !validWin32Component(p[start:i]) {
			return false
		}
		start = i + 1
	}
	return true
}

func validWin32Component(s string) bool {
	if win32Reserved(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ':', '<', '>', '"', '|', '?', '*':
			return false
		default:
			if c < 0x20 {
				return false
			}
		}
	}
	if s == "" || s == "." || s == ".." {
		return true
	}
	last := s[len(s)-1]
	return last != ' ' && last != '.'
}

// win32Reserved reports a component that names a DOS device: the name, then
// optional spaces, then the end, an extension or a stream (`nul.txt`,
// `CON :x`).
func win32Reserved(s string) bool {
	n := 0
	switch {
	case hasUpperPrefix(s, "AUX"), hasUpperPrefix(s, "NUL"), hasUpperPrefix(s, "PRN"):
		n = 3
	case hasUpperPrefix(s, "CONIN$"):
		n = 6
	case hasUpperPrefix(s, "CONOUT$"):
		n = 7
	case hasUpperPrefix(s, "CON"):
		n = 3
	case hasUpperPrefix(s, "COM") && len(s) > 3 && s[3] >= '1' && s[3] <= '9':
		n = 4
	case hasUpperPrefix(s, "LPT") && len(s) > 3 && s[3] >= '0' && s[3] <= '9':
		n = 4
	default:
		return false
	}
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n == len(s) || s[n] == '.' || s[n] == ':'
}

// hasUpperPrefix compares ASCII letters without case; strings.EqualFold would
// also fold the Kelvin sign into k, which Windows does not.
func hasUpperPrefix(s, upper string) bool {
	if len(s) < len(upper) {
		return false
	}
	for i := 0; i < len(upper); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != upper[i] {
			return false
		}
	}
	return true
}

func asciiLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
