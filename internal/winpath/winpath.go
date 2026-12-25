// Package winpath holds the Windows path rules git applies and path/filepath
// does not.
package winpath

// Rooted reports a path rooted on no drive: "/g/x" or `\g\x`. git takes it as
// absolute on Windows (is_absolute_path, abspath.h: is_dir_sep(path[0]) ||
// has_dos_drive_prefix(path)); filepath.IsAbs does not.
//
// Two leading separators name a volume of their own (UNC, device), and `\?`
// starts the NT namespace: neither is rooted here.
func Rooted(p string) bool {
	if p == "" || !isSep(p[0]) {
		return false
	}
	return len(p) == 1 || !isSep(p[1]) && p[1] != '?'
}

func isSep(c byte) bool { return c == '/' || c == '\\' }
