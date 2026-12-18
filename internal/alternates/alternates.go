// Package alternates is the one port of how git reads objects/info/alternates
// (parse_alternates, odb/source-files.c, git/git effcdde), shared by the
// packages that must agree with git about which entries exist: the gitproto
// alternates walk and the odb store's refusal of a repository that has any.
package alternates

import (
	"os"
	"path/filepath"
	"strings"
)

// GetwdFn is the seam for RealPath's working-directory lookup.
var GetwdFn = os.Getwd

// RealPath is git's strbuf_realpath: absolute, symbolic links resolved (so a
// "link/.." entry names what git opens, not the text-cleaned path).
func RealPath(p string) (string, error) {
	if !filepath.IsAbs(p) {
		// filepath.Abs would Clean, folding "link/.." textually.
		wd, err := GetwdFn()
		if err != nil {
			return "", err
		}
		p = wd + "/" + p
	}
	return filepath.EvalSymlinks(p)
}

// UnquoteC ports git's unquote_c_style (quote.c, git/git effcdde): s starts at
// the opening double quote; it returns the unquoted text and the index one past
// the closing quote. Only the escapes \a \b \f \n \r \t \v \\ \" and three
// octal digits with a first digit 0-3 are accepted; anything else, or a
// missing closing quote, is a failure.
func UnquoteC(s string) (string, int, bool) {
	if s == "" || s[0] != '"' {
		return "", 0, false
	}
	var sb strings.Builder
	i := 1
	for {
		j := strings.IndexAny(s[i:], "\"\\")
		if j < 0 {
			return "", 0, false
		}
		sb.WriteString(s[i : i+j])
		i += j
		c := s[i]
		i++
		if c == '"' {
			return sb.String(), i, true
		}
		if i >= len(s) {
			return "", 0, false
		}
		ch := s[i]
		i++
		switch ch {
		case 'a':
			ch = '\a'
		case 'b':
			ch = '\b'
		case 'f':
			ch = '\f'
		case 'n':
			ch = '\n'
		case 'r':
			ch = '\r'
		case 't':
			ch = '\t'
		case 'v':
			ch = '\v'
		case '\\', '"':
		case '0', '1', '2', '3':
			if i+1 >= len(s) || s[i] < '0' || s[i] > '7' || s[i+1] < '0' || s[i+1] > '7' {
				return "", 0, false
			}
			ch = (ch-'0')<<6 | (s[i]-'0')<<3 | (s[i+1] - '0')
			i += 2
		default:
			return "", 0, false
		}
		sb.WriteByte(ch)
	}
}

// Parse ports parse_alternates for a "\n"-separated file: a C string (cut at a
// NUL); "#" consumes to the separator; a quoted entry that unquotes is taken,
// one that does not is taken raw to the separator; one character after the
// entry is skipped (so text trailing a closing quote is read on from its second
// character); a relative entry is joined to the realpath of base; the result is
// realpath'd, and an entry that does not resolve is skipped.
func Parse(s, base string) []string {
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	var out []string
	for len(s) > 0 {
		var entry string
		end := -1
		switch {
		case s[0] == '#':
			end = len(s)
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				end = i
			}
		case s[0] == '"':
			if u, e, ok := UnquoteC(s); ok {
				entry, end = u, e
			}
		}
		if end < 0 {
			end = len(s)
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				end = i
			}
			entry = s[:end]
		}
		if end < len(s) {
			end++
		}
		s = s[end:]
		// git keeps the entry as a C string: an escaped \000 ends it.
		if i := strings.IndexByte(entry, 0); i >= 0 {
			entry = entry[:i]
		}
		if entry == "" {
			continue
		}
		path := entry
		if !filepath.IsAbs(entry) && base != "" {
			rb, err := RealPath(base)
			if err != nil {
				continue
			}
			path = rb + "/" + entry
		}
		r, err := RealPath(path)
		if err != nil {
			continue
		}
		out = append(out, r)
	}
	return out
}
