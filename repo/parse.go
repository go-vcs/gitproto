package repo

import (
	"bytes"
	"errors"
)

// The parsers below take bytes the caller has already bounded; each is also
// safe on any input (they are fuzzed) and returns only ErrNotRepository
// errors.

const gitfilePrefix = "gitdir: "

var errBadFile = errors.New("malformed file")

// isSpace is C's isspace: what git trims from the end of these files.
func isSpace(c byte) bool {
	return c == ' ' || (c >= '\t' && c <= '\r')
}

// oneLine returns b with trailing whitespace trimmed, refusing an empty
// result, a NUL and an embedded line break (a second line would otherwise end
// up inside the path, where git would fail to find it anyway).
func oneLine(b []byte, trim bool) (string, error) {
	for trim && len(b) > 0 && isSpace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	if len(b) == 0 {
		return "", errBadFile
	}
	if bytes.IndexByte(b, 0) >= 0 || bytes.IndexByte(b, '\n') >= 0 || bytes.IndexByte(b, '\r') >= 0 {
		return "", errBadFile
	}
	return string(b), nil
}

// parseGitfile parses the content of a `.git` file (gitrepository-layout(5)):
// "gitdir: " followed by one path.
func parseGitfile(b []byte) (string, error) {
	rest, ok := bytes.CutPrefix(b, []byte(gitfilePrefix))
	if !ok {
		return "", errBadFile
	}
	// git (read_gitfile_gently) strips only the line break: a path that ends
	// with a space is that path, and then it is not found.
	for len(rest) > 0 && (rest[len(rest)-1] == '\n' || rest[len(rest)-1] == '\r') {
		rest = rest[:len(rest)-1]
	}
	return oneLine(rest, false)
}

// parseCommondir parses the content of a `commondir` or worktree `gitdir`
// file: one path.
func parseCommondir(b []byte) (string, error) { return oneLine(b, true) }

// validHEAD reports whether b is what a HEAD file holds: a symbolic ref into
// refs/, or an object name (40 hexadecimal digits).
func validHEAD(b []byte) bool {
	for len(b) > 0 && isSpace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	// A NUL needs no test of its own: it is a control character in a ref name
	// and not a hexadecimal digit in an object name.
	if rest, ok := bytes.CutPrefix(b, []byte("ref:")); ok {
		rest = bytes.TrimLeft(rest, " \t")
		if !bytes.HasPrefix(rest, []byte("refs/")) || len(rest) == len("refs/") {
			return false
		}
		for _, c := range rest {
			if c < ' ' || c == 0x7f || c == '\\' {
				return false
			}
		}
		// check_refname_format: no empty component, none starting with
		// "." (so no "." or ".."): the target never leaves refs/.
		for _, comp := range bytes.Split(rest, []byte("/")) {
			if len(comp) == 0 || comp[0] == '.' {
				return false
			}
		}
		return true
	}
	if len(b) != 40 {
		return false
	}
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
