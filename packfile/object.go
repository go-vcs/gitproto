package packfile

import (
	"bytes"
	"fmt"
	"hash"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pjbgf/sha1cd"
)

// Link is a reference from one object to another, as `git fsck` follows them.
type Link struct {
	// From is the referring object (set by Index, not by ParseObject).
	From ID
	// To is the referenced object.
	To ID
	// Want is the type the reference requires (a tree entry of mode 40000
	// must be a tree), or 0 when any type is acceptable.
	Want Type
}

// ErrCollision wraps ErrCorrupt: the SHA-1 of an object showed the signature
// of a collision attack (the detection git uses, SHA-1DC), or an object had the
// id of a different one already in the store.
var ErrCollision = fmt.Errorf("%w: SHA-1 collision", ErrCorrupt)

// newObjectHash starts the collision-detecting SHA-1 of an object (SHA-1DC,
// github.com/pjbgf/sha1cd, as `git` is built by default).
func newObjectHash(t Type, n int) hash.Hash {
	h := sha1cd.New()
	h.Write(objHeader(t, n))
	return h
}

// objectID ends h: the id, or ErrCollision when the input carried the
// signature of a collision attack.
func objectID(h hash.Hash) (ID, error) {
	var id ID
	sum, collision := h.(interface {
		CollisionResistantSum([]byte) ([]byte, bool)
	}).CollisionResistantSum(nil)
	if collision {
		return id, ErrCollision
	}
	copy(id[:], sum)
	return id, nil
}

func hashObjectCD(t Type, data []byte) (ID, error) {
	h := newObjectHash(t, len(data))
	h.Write(data)
	return objectID(h)
}

func objHeader(t Type, n int) []byte {
	b := make([]byte, 0, 16)
	b = append(b, t.String()...)
	b = append(b, ' ')
	b = strconv.AppendInt(b, int64(n), 10)
	return append(b, 0)
}

// ParseObject checks an object the way `git index-pack --strict` (fsck)
// does, for the properties a forge relies on, and returns the references the
// connectivity check must follow. Blobs have none. It refuses: a commit
// without exactly one well-formed tree line, a malformed parent, author or
// committer line; a tag without a well-formed object, type, tag and tagger
// line; a tree with a malformed entry, a mode other than 100644, 100755,
// 120000, 40000 or 160000, an empty name or one containing "/", the names
// ".", ".." and ".git" (in any case, with the NTFS spellings "git~1", trailing
// spaces or dots and ":stream", and the HFS+ spellings with ignorable code
// points), a symbolic link named ".gitmodules" (same spellings), entries out
// of git's order, or duplicate names. The content of a .gitmodules blob is
// not checked.
func ParseObject(t Type, data []byte) ([]Link, error) {
	return parseObject(t, data, math.MaxInt)
}

// parseObject is ParseObject with a bound: more than max links is refused with
// ErrLimit before the link that crosses it is stored, so a hostile tree costs
// at most max links of memory, not one per 24 bytes of the object.
func parseObject(t Type, data []byte, max int) ([]Link, error) {
	switch t {
	case Blob:
		return nil, nil
	case Commit:
		return parseCommit(data, max)
	case Tag:
		return parseTag(data, max)
	case Tree:
		return parseTree(data, max)
	}
	return nil, corrupt("unknown object type %d", uint8(t))
}

func hexID(b []byte) (ID, bool) {
	id, err := ParseID(string(b))
	return id, err == nil
}

// nextLine returns the line (without LF) and the rest, or ok=false when there
// is no LF.
func nextLine(b []byte) (line, rest []byte, ok bool) {
	i := bytes.IndexByte(b, '\n')
	if i < 0 {
		return nil, b, false
	}
	return b[:i], b[i+1:], true
}

func errLinks() error { return limitErr("more references between objects than the limit") }

func parseCommit(b []byte, max int) ([]Link, error) {
	var links []Link
	if max < 1 {
		return nil, errLinks()
	}
	line, b, ok := nextLine(b)
	v, has := bytes.CutPrefix(line, []byte("tree "))
	if !ok || !has {
		return nil, corrupt("commit: first line is not a tree line")
	}
	id, ok := hexID(v)
	if !ok {
		return nil, corrupt("commit: malformed tree id")
	}
	links = append(links, Link{To: id, Want: Tree})
	for {
		line, b, ok = nextLine(b)
		v, has = bytes.CutPrefix(line, []byte("parent "))
		if !ok || !has {
			break
		}
		id, ok := hexID(v)
		if !ok {
			return nil, corrupt("commit: malformed parent id")
		}
		if len(links) >= max {
			return nil, errLinks()
		}
		links = append(links, Link{To: id, Want: Commit})
	}
	v, has = bytes.CutPrefix(line, []byte("author "))
	if !ok || !has || !validIdent(v) {
		return nil, corrupt("commit: missing or malformed author line")
	}
	line, _, ok = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("committer "))
	if !ok || !has || !validIdent(v) {
		return nil, corrupt("commit: missing or malformed committer line")
	}
	return links, nil
}

func parseTag(b []byte, max int) ([]Link, error) {
	if max < 1 {
		return nil, errLinks()
	}
	line, b, ok := nextLine(b)
	v, has := bytes.CutPrefix(line, []byte("object "))
	if !ok || !has {
		return nil, corrupt("tag: first line is not an object line")
	}
	id, ok := hexID(v)
	if !ok {
		return nil, corrupt("tag: malformed object id")
	}
	line, b, ok = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("type "))
	if !ok || !has {
		return nil, corrupt("tag: missing type line")
	}
	var want Type
	switch string(v) {
	case "commit":
		want = Commit
	case "tree":
		want = Tree
	case "blob":
		want = Blob
	case "tag":
		want = Tag
	default:
		return nil, corrupt("tag: unknown target type")
	}
	line, b, ok = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("tag "))
	if !ok || !has || len(v) == 0 {
		return nil, corrupt("tag: missing tag line")
	}
	for _, c := range v {
		if c < 32 || c == 127 {
			return nil, corrupt("tag: control byte in the tag name")
		}
	}
	// "tagger" is optional (very old tags have none); when present it must
	// be well formed.
	if line, _, ok = nextLine(b); ok {
		if v, has = bytes.CutPrefix(line, []byte("tagger ")); has && !validIdent(v) {
			return nil, corrupt("tag: malformed tagger line")
		}
	}
	return []Link{{To: id, Want: want}}, nil
}

// validIdent checks "Name <email> <digits> <+|-hhmm>".
func validIdent(b []byte) bool {
	lt := bytes.IndexByte(b, '<')
	gt := bytes.IndexByte(b, '>')
	if lt < 0 || gt < lt {
		return false
	}
	if lt > 0 && b[lt-1] != ' ' {
		return false
	}
	if bytes.IndexByte(b[:lt], '>') >= 0 || bytes.IndexByte(b[lt+1:gt], '<') >= 0 {
		return false
	}
	rest, has := bytes.CutPrefix(b[gt+1:], []byte(" "))
	if !has {
		return false
	}
	date, zone, has := bytes.Cut(rest, []byte(" "))
	if !has || len(date) == 0 || len(date) > 20 || (len(date) > 1 && date[0] == '0') {
		return false
	}
	for _, c := range date {
		if c < '0' || c > '9' {
			return false
		}
	}
	if len(zone) != 5 || (zone[0] != '+' && zone[0] != '-') {
		return false
	}
	for _, c := range zone[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func parseTree(b []byte, max int) ([]Link, error) {
	var links []Link
	var prev []byte
	var prevDir bool
	for len(b) > 0 {
		sp := bytes.IndexByte(b, ' ')
		if sp < 0 {
			return nil, corrupt("tree: entry without a mode")
		}
		mode := b[:sp]
		b = b[sp+1:]
		nul := bytes.IndexByte(b, 0)
		if nul < 0 || len(b) < nul+1+20 {
			return nil, corrupt("tree: truncated entry")
		}
		name := b[:nul]
		var id ID
		copy(id[:], b[nul+1:nul+21])
		b = b[nul+21:]
		var want Type
		isDir := false
		switch string(mode) {
		case "100644", "100755", "120000":
			want = Blob
		case "40000":
			want, isDir = Tree, true
		case "160000":
			want = 0 // a gitlink names a commit of another repository
		default:
			return nil, corrupt("tree: bad mode %q", clipBytes(mode))
		}
		if len(name) == 0 || bytes.IndexByte(name, '/') >= 0 {
			return nil, corrupt("tree: empty entry name or one containing '/'")
		}
		if s := string(name); s == "." || s == ".." || isDotGit(s) {
			return nil, corrupt("tree: forbidden entry name %q", clipBytes(name))
		}
		if string(mode) == "120000" && isDotGitmodules(string(name)) {
			return nil, corrupt("tree: %q is a symbolic link", clipBytes(name))
		}
		if prev != nil {
			if c := compareTreeNames(prev, prevDir, name, isDir); c >= 0 {
				if c == 0 {
					return nil, corrupt("tree: duplicate entry %q", clipBytes(name))
				}
				return nil, corrupt("tree: entries not sorted at %q", clipBytes(name))
			}
		}
		prev, prevDir = append(prev[:0], name...), isDir
		if string(mode) != "160000" {
			if len(links) >= max {
				return nil, errLinks()
			}
			links = append(links, Link{To: id, Want: want})
		}
	}
	return links, nil
}

func clipBytes(b []byte) string {
	if len(b) > 40 {
		b = b[:40]
	}
	return string(b)
}

// hfsIgnorable reports the code points HFS+ ignores when comparing names.
func hfsIgnorable(r rune) bool {
	return r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e ||
		r >= 0x206a && r <= 0x206f || r == 0xfeff
}

// hfsFold strips the HFS+ ignorable code points and folds ASCII case.
func hfsFold(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || hfsIgnorable(r) {
			if r == utf8.RuneError {
				b.WriteRune(r)
			}
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// ntfsTrim removes what NTFS drops at the end of a name: spaces and dots.
func ntfsTrim(s string) string { return strings.TrimRight(s, " .") }

// isDotGit is git fsck's verify_path for ".git": the name in any case, with
// NTFS spellings (trailing spaces or dots, an alternate data stream
// ".git:x", the short name "git~1") and HFS+ spellings (ignorable code points
// inside).
func isDotGit(s string) bool {
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i] // NTFS alternate data stream
	}
	for _, v := range []string{s, hfsFold(s)} {
		v = ntfsTrim(strings.ToLower(v))
		if v == ".git" || v == "git~1" {
			return true
		}
	}
	return false
}

// isDotGitmodules is the same for ".gitmodules" (short names "gitmod~1" and
// the checksum-based "gi7eba~1"). Only the name is checked here: the blob a
// .gitmodules entry names is not parsed, so a hostile submodule URL or path
// in it is the caller's to refuse.
func isDotGitmodules(s string) bool {
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	for _, v := range []string{s, hfsFold(s)} {
		v = ntfsTrim(strings.ToLower(v))
		if v == ".gitmodules" || v == "gitmod~1" || v == "gi7eba~1" {
			return true
		}
	}
	return false
}

// compareTreeNames orders entries as git does: bytewise, a directory's name
// being followed by an implicit '/'. It returns 0 for equal names whatever
// their kind (a file and a directory of the same name are duplicates).
func compareTreeNames(a []byte, aDir bool, b []byte, bDir bool) int {
	if bytes.Equal(a, b) {
		return 0
	}
	n := min(len(a), len(b))
	if c := bytes.Compare(a[:n], b[:n]); c != 0 {
		return c
	}
	var ca, cb byte
	if len(a) > n {
		ca = a[n]
	} else if aDir {
		ca = '/'
	}
	if len(b) > n {
		cb = b[n]
	} else if bDir {
		cb = '/'
	}
	if ca < cb {
		return -1
	}
	return 1
}
