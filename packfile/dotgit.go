package packfile

import (
	"strings"
	"unicode/utf8"
)

// This file ports git's name checks for tree entries (fsck.c, utf8.c, path.c:
// is_hfs_dotgit, is_hfs_dotgitmodules, is_ntfs_dotgit, is_ntfs_dotgitmodules)
// as exactly as Go allows. The differential test (dotgit_git_test.go) runs
// `git fsck --strict` on the same trees.

// hfsNext returns the next code point of s as git's next_hfs_char does, and
// the rest of s: the code points HFS+ ignores are skipped, ASCII is folded to
// lower case, and a malformed UTF-8 sequence returns 0 (which git's callers
// read as the end of the name).
func hfsNext(s string) (rune, string) {
	for {
		// The empty string decodes as (RuneError, 0): the end of the name.
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n <= 1 || r >= 0xfdd0 && r <= 0xfdef || r&0xfffe == 0xfffe {
			// pick_one_utf8_char rejects malformed sequences, surrogates and
			// the noncharacters.
			return 0, ""
		}
		s = s[n:]
		switch {
		case r >= 0x200c && r <= 0x200f, r >= 0x202a && r <= 0x202e,
			r >= 0x206a && r <= 0x206f, r == 0xfeff:
			continue
		}
		if r < 0x80 {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
		}
		return r, s
	}
}

// hfsDotGeneric is is_hfs_dot_generic: "." then needle (lower case), ignoring
// the code points HFS+ ignores, then the end of the name.
func hfsDotGeneric(name, needle string) bool {
	c, rest := hfsNext(name)
	if c != '.' {
		return false
	}
	for i := 0; i < len(needle); i++ {
		c, rest = hfsNext(rest)
		if c != rune(needle[i]) {
			return false
		}
	}
	c, _ = hfsNext(rest)
	return c == 0 || c == '/'
}

func isHFSDotGit(name string) bool        { return hfsDotGeneric(name, "git") }
func isHFSDotGitmodules(name string) bool { return hfsDotGeneric(name, "gitmodules") }

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// hasPrefixFold is strncasecmp(name, prefix, len(prefix)) == 0 for an ASCII
// prefix; a name shorter than the prefix does not match.
func hasPrefixFold(name, prefix string) bool {
	if len(name) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if lowerASCII(name[i]) != prefix[i] {
			return false
		}
	}
	return true
}

// at returns name[i], or 0 past its end (the C string's NUL).
func at(name string, i int) byte {
	if i < len(name) {
		return name[i]
	}
	return 0
}

// isNTFSDotGit is is_ntfs_dotgit: ".git" or the short name "git~1", followed
// by nothing but spaces and dots up to the end of the name or a '\', '/' or
// ':' (an alternate data stream).
func isNTFSDotGit(name string) bool { return ntfsAnyComponent(name, isNTFSDotGitHead) }

// ntfsAnyComponent applies f to name and to what follows each '\': Windows
// reads a backslash as a directory separator, so "a\.git" names ".git" (git
// restarts its check after every backslash; found by the differential test).
// A '/' ends the name, as it does a tree entry's.
//
// One pass: the end of the name (its first '/') is found once, and the search
// for the next backslash runs inside name[start:end] only, so the total work
// is linear in len(name) (it was quadratic: a name of backslashes rescanned
// the rest of itself for '/' after each one). f itself stops at the first
// backslash, so every call reads its own component only.
func ntfsAnyComponent(name string, f func(string) bool) bool {
	end := strings.IndexByte(name, '/')
	if end < 0 {
		end = len(name)
	}
	for start := 0; ; {
		if f(name[start:]) {
			return true
		}
		i := strings.IndexByte(name[start:end], '\\')
		if i < 0 {
			return false
		}
		start += i + 1
	}
}

func isNTFSDotGitHead(name string) bool {
	i := 0
	switch c := at(name, 0); {
	case c == '.':
		if !hasPrefixFold(name[1:], "git") {
			return false
		}
		i = 4
	case c == 'g' || c == 'G':
		if !hasPrefixFold(name, "git") || at(name, 3) != '~' || at(name, 4) != '1' {
			return false
		}
		i = 5
	default:
		return false
	}
	for ; ; i++ {
		c := at(name, i)
		if c == 0 || c == '\\' || c == '/' || c == ':' {
			return true
		}
		if c != '.' && c != ' ' {
			return false
		}
	}
}

// isNTFSDotGeneric is is_ntfs_dot_generic: the dot name (".gitmodules"), its
// short names ("gitmod~1" to "gitmod~4") and the fall-back short name made of
// the checksum prefix ("gi7eba~1"...), each followed by spaces and dots up to
// the end or an alternate data stream.
func isNTFSDotGeneric(name, dotName, shortPrefix string) bool {
	tail := func(i int) bool {
		for ; ; i++ {
			c := at(name, i)
			// A backslash ends the name as well: recent git (the one on
			// Windows runners) reads ".gitmodules\x" as ".gitmodules",
			// older git does not; refusing both is the safe side.
			if c == 0 || c == ':' || c == '\\' {
				return true
			}
			if c != ' ' && c != '.' {
				return false
			}
		}
	}
	if at(name, 0) == '.' && hasPrefixFold(name[min(1, len(name)):], dotName) {
		return tail(len(dotName) + 1)
	}
	if hasPrefixFold(name, dotName[:6]) && at(name, 6) == '~' && at(name, 7) >= '1' && at(name, 7) <= '4' {
		return tail(8)
	}
	sawTilde := false
	for i := 0; i < 8; i++ {
		c := at(name, i)
		switch {
		case c == 0:
			return false
		case sawTilde:
			if c < '0' || c > '9' {
				return false
			}
		case c == '~':
			i++
			if d := at(name, i); d < '1' || d > '9' {
				return false
			}
			sawTilde = true
		case i >= 6:
			return false
		case c&0x80 != 0:
			return false
		case lowerASCII(c) != shortPrefix[i]:
			return false
		}
	}
	return tail(8)
}

func isNTFSDotGitmodules(name string) bool {
	return ntfsAnyComponent(name, func(n string) bool { return isNTFSDotGeneric(n, "gitmodules", "gi7eba") })
}

// isDotGit reports the names git refuses as ".git" in a tree: its HFS+ and
// NTFS spellings.
func isDotGit(name string) bool { return isHFSDotGit(name) || isNTFSDotGit(name) }

// IsDotGit reports whether the path component name is ".git" or one of its
// spellings that a case-insensitive or Unicode-normalising file system maps to
// it (".GIT", "git~1", ".git " and ".git." on NTFS, HFS+ ignorable code points),
// the same test ParseObject applies to a tree entry. A caller that reads paths
// from an index must refuse such a component too: git never stores one.
func IsDotGit(name string) bool { return isDotGit(name) }

// isDotGitmodules is the same for ".gitmodules", which must not be a symbolic
// link (a link to a file outside the tree that git would then read as the
// submodule configuration).
func isDotGitmodules(name string) bool { return isHFSDotGitmodules(name) || isNTFSDotGitmodules(name) }

// forbiddenTreeName reports why a tree entry's name is refused, or "". mode is
// the entry's mode string.
func forbiddenTreeName(name, mode string) string {
	switch {
	case name == "":
		return "forbidden empty name"
	case strings.IndexByte(name, '/') >= 0:
		return "forbidden name containing '/'"
	case name == "." || name == "..":
		return "forbidden name . or .."
	case isDotGit(name):
		return "forbidden name that is .git"
	case mode == "120000" && isDotGitmodules(name):
		return "forbidden .gitmodules as a symbolic link"
	}
	return ""
}
