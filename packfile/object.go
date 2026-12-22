package packfile

import (
	"bytes"
	"fmt"
	"hash"
	"math"
	"strconv"
	"unsafe"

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
//
// It is a variable only so that a test can stand a hash that reports a
// collision in its place: no real collision is committed to the repository.
var newObjectHash = func(t Type, n int) hash.Hash {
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
// spaces or dots, ":stream" and a '\' before the name, and the HFS+
// spellings with ignorable code points), a symbolic link named ".gitmodules"
// (same spellings, with the short names "gitmod~1" to "gitmod~4" and
// "gi7eba~N"), entries out of git's order, or duplicate names. The spellings
// are ported from git's is_hfs_dotgit and is_ntfs_dotgit, and a test runs
// `git fsck --strict` on every one. The content of a .gitmodules blob is not
// checked.
func ParseObject(t Type, data []byte) ([]Link, error) {
	return parseObject(t, data, math.MaxInt)
}

// EachTreeLink parses a tree exactly as ParseObject(Tree, data) does and hands
// each link to fn as it is found, storing none: no slice of the links of a
// large tree is allocated. More than max links is refused with ErrLimit before
// the link that crosses it is given. An error of fn stops the parse and is
// returned as it is. Unlike ParseObject, a tree that is refused part way has
// already given the links before the fault: a caller that must not act on a
// bad tree uses ParseObject.
func EachTreeLink(data []byte, max int, fn func(Link) error) error {
	return parseTree(data, &linkSink{max: max, each: fn})
}

// parseObject is ParseObject with a bound: more than max links is refused with
// ErrLimit before the link that crosses it is stored, so a hostile tree costs
// at most max links of memory, not one per 24 bytes of the object.
func parseObject(t Type, data []byte, max int) ([]Link, error) {
	s := &linkSink{max: max}
	if t == Tree {
		// One allocation of the right size, not a doubling that zeroes and
		// copies the links of a large tree several times.
		s.links = make([]Link, 0, min(treeEntries(data), max))
	}
	if err := parseInto(t, data, s); err != nil {
		return nil, err
	}
	return s.links, nil
}

// treeEntries counts the entries of a tree by their NUL and the 20 bytes that
// follow it. It trusts nothing: on a malformed tree the count is only a
// capacity hint, and parseTree decides.
func treeEntries(data []byte) int {
	n := 0
	for len(data) > 0 {
		j := bytes.IndexByte(data, 0)
		if j < 0 || len(data) < j+1+20 {
			break
		}
		data = data[j+1+20:]
		n++
	}
	return n
}

// parseInto parses an object, adding its links to s (which charges them to the
// budget as it grows). On an error s may hold the links found before it.
func parseInto(t Type, data []byte, s *linkSink) error {
	switch t {
	case Blob:
		return nil
	case Commit:
		return parseCommit(data, s)
	case Tag:
		return parseTag(data, s)
	case Tree:
		return parseTree(data, s)
	}
	return corrupt("unknown object type %d", uint8(t))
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

func parseCommit(b []byte, s *linkSink) error {
	line, b, ok := nextLine(b)
	v, has := bytes.CutPrefix(line, []byte("tree "))
	if !ok || !has {
		return corrupt("commit: first line is not a tree line")
	}
	id, ok := hexID(v)
	if !ok {
		return corrupt("commit: malformed tree id")
	}
	if err := s.add(Link{To: id, Want: Tree}); err != nil {
		return err
	}
	for {
		line, b, ok = nextLine(b)
		v, has = bytes.CutPrefix(line, []byte("parent "))
		if !ok || !has {
			break
		}
		id, ok := hexID(v)
		if !ok {
			return corrupt("commit: malformed parent id")
		}
		if err := s.add(Link{To: id, Want: Commit}); err != nil {
			return err
		}
	}
	v, has = bytes.CutPrefix(line, []byte("author "))
	if !ok || !has || !validIdent(v) {
		return corrupt("commit: missing or malformed author line")
	}
	line, _, ok = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("committer "))
	if !ok || !has || !validIdent(v) {
		return corrupt("commit: missing or malformed committer line")
	}
	return nil
}

func parseTag(b []byte, s *linkSink) error {
	line, b, ok := nextLine(b)
	v, has := bytes.CutPrefix(line, []byte("object "))
	if !ok || !has {
		return corrupt("tag: first line is not an object line")
	}
	id, ok := hexID(v)
	if !ok {
		return corrupt("tag: malformed object id")
	}
	line, b, ok = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("type "))
	if !ok || !has {
		return corrupt("tag: missing type line")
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
		return corrupt("tag: unknown target type")
	}
	line, b, ok = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("tag "))
	if !ok || !has || len(v) == 0 {
		return corrupt("tag: missing tag line")
	}
	for _, c := range v {
		if c < 32 || c == 127 {
			return corrupt("tag: control byte in the tag name")
		}
	}
	// "tagger" is optional (very old tags have none); when present it must
	// be well formed.
	if line, _, ok = nextLine(b); ok {
		if v, has = bytes.CutPrefix(line, []byte("tagger ")); has && !validIdent(v) {
			return corrupt("tag: malformed tagger line")
		}
	}
	return s.add(Link{To: id, Want: want})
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

func parseTree(b []byte, s *linkSink) error {
	var prev []byte
	var prevDir bool
	defer s.releaseCands()
	for len(b) > 0 {
		sp := bytes.IndexByte(b, ' ')
		if sp < 0 {
			return corrupt("tree: entry without a mode")
		}
		mode := b[:sp]
		b = b[sp+1:]
		nul := bytes.IndexByte(b, 0)
		if nul < 0 || len(b) < nul+1+20 {
			return corrupt("tree: truncated entry")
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
			return corrupt("tree: bad mode %q", clipBytes(mode))
		}
		// The name checks read the name a few times: that work is charged and
		// the deadline is looked at, before they run.
		if err := s.scan(len(name)); err != nil {
			return err
		}
		// No copy: a name may be as long as the object, and is only read.
		if why := forbiddenTreeName(bstr(name), string(mode)); why != "" {
			return corrupt("tree: %s: %q", why, clipBytes(name))
		}
		if prev != nil {
			v, err := s.verifyOrdered(prev, prevDir, name, isDir)
			if err != nil {
				return err
			}
			switch v {
			case treeHasDups:
				return corrupt("tree: duplicate entry %q", clipBytes(name))
			case treeUnordered:
				return corrupt("tree: entries not sorted at %q", clipBytes(name))
			}
		}
		prev, prevDir = name, isDir // a view of the object: no copy of a long name
		if string(mode) != "160000" {
			if err := s.add(Link{To: id, Want: want}); err != nil {
				return err
			}
		}
	}
	return nil
}

func clipBytes(b []byte) string {
	if len(b) > 40 {
		b = b[:40]
	}
	return string(b)
}

// bstr views b as a string without copying it: a name may be as long as the
// object and is only read.
func bstr(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

const (
	treeUnordered = -1
	treeHasDups   = -2
)

func lessThanSlash(c byte) bool { return c > 0 && c < '/' }

// verifyOrdered is fsck.c's verify_ordered, ported line for line (git/git
// fsck.c, "static int verify_ordered"): entries are ordered bytewise with a
// directory's name followed by an implicit '/', and a file and a directory of
// the same name are duplicates even when they are not adjacent in that order
// ("foo", "foo.bar", "foo/"): the non-directory candidates (a name followed by
// a character below '/') are kept on a stack, and a directory is checked
// against it. It returns 0, treeUnordered or treeHasDups.
func (s *linkSink) verifyOrdered(n1 []byte, d1 bool, n2 []byte, d2 bool) (int, error) {
	n := min(len(n1), len(n2))
	if c := bytes.Compare(n1[:n], n2[:n]); c < 0 {
		return 0, nil
	} else if c > 0 {
		return treeUnordered, nil
	}
	// The first n bytes are the same: order the next one, a NUL (the end of
	// the name) being a '/' for a directory.
	var c1, c2 byte
	if len(n1) > n {
		c1 = n1[n]
	}
	if len(n2) > n {
		c2 = n2[n]
	}
	if c1 == 0 && c2 == 0 {
		return treeHasDups, nil
	}
	if c1 == 0 && d1 {
		c1 = '/'
	}
	if c2 == 0 && d2 {
		c2 = '/'
	}
	if c1 == 0 && lessThanSlash(c2) {
		if err := s.pushCand(n1); err != nil {
			return 0, err
		}
	} else if c2 == '/' && lessThanSlash(c1) {
		for len(s.cands) > 0 {
			f := s.cands[len(s.cands)-1]
			s.cands = s.cands[:len(s.cands)-1]
			rest, ok := bytes.CutPrefix(n2, f)
			if !ok {
				continue
			}
			if len(rest) == 0 {
				return treeHasDups, nil
			}
			if lessThanSlash(rest[0]) {
				s.cands = append(s.cands, f) // within the capacity just popped
				break
			}
		}
	}
	if c1 < c2 {
		return 0, nil
	}
	return treeUnordered, nil
}

// pushCand puts a name on the candidates' stack, charging the stack's growth.
func (s *linkSink) pushCand(name []byte) error {
	if s.b != nil && len(s.cands) == cap(s.cands) {
		var err error
		if s.cands, err = growTo(s.b, s.cands, len(s.cands)+1); err != nil {
			return err
		}
	}
	s.cands = append(s.cands, name)
	return nil
}

// releaseCands gives back what the candidates' stack was charged.
func (s *linkSink) releaseCands() {
	if s.b != nil {
		s.b.releaseLive(int64(cap(s.cands)) * int64(unsafe.Sizeof([]byte(nil))))
	}
	s.cands = nil
}
