package objects

import (
	"bytes"
	"strings"
)

// Entry is a tree entry.
type Entry struct {
	// Mode is the entry's mode as written, without a leading zero ("040000" is
	// refused as non-canonical, see ErrNonCanonical); "100664" gives
	// ModeDeprecated (use Mode.Canonical for what git writes today).
	Mode Mode
	Name string
	ID   ID
}

// TreeObject is a decoded tree.
type TreeObject struct {
	Entries []Entry
}

// Encode returns the object content as git writes it (modes without a leading
// zero). It refuses what DecodeTree refuses (a mode that is not a file, symlink,
// directory or gitlink, an empty name, ".", "..", a name holding '/' or NUL, too
// many entries or too large an object), so it only emits what DecodeTree reads
// back as the same value.
func (t *TreeObject) Encode() ([]byte, error) {
	if len(t.Entries) > maxTreeEntries {
		return nil, limit("tree: more than %d entries", maxTreeEntries)
	}
	var b strings.Builder
	for _, e := range t.Entries {
		if !e.Mode.valid() {
			return nil, corrupt("tree: bad mode %o", uint32(e.Mode))
		}
		if err := checkEntryName([]byte(e.Name)); err != nil {
			return nil, err
		}
		b.WriteString(e.Mode.String() + " " + e.Name)
		b.WriteByte(0)
		b.Write(e.ID[:])
		if err := checkSize(b.Len()); err != nil {
			return nil, err
		}
	}
	return []byte(b.String()), nil
}

// DecodeTree decodes the inflated content of a tree object. Entries stay in
// the order written. A name that is empty, ".", "..", or holds '/' or NUL is
// refused: it could make a checkout write outside its directory.
func DecodeTree(data []byte) (*TreeObject, error) {
	if err := checkSize(len(data)); err != nil {
		return nil, err
	}
	t := &TreeObject{}
	for b := data; len(b) > 0; {
		sp := bytes.IndexByte(b, ' ')
		if sp < 0 {
			return nil, corrupt("tree: entry without a mode")
		}
		mode, err := parseMode(b[:sp])
		if err != nil {
			return nil, err
		}
		b = b[sp+1:]
		nul := bytes.IndexByte(b, 0)
		if nul < 0 || len(b)-nul-1 < len(ID{}) {
			return nil, corrupt("tree: truncated entry")
		}
		name := b[:nul]
		if err := checkEntryName(name); err != nil {
			return nil, err
		}
		if len(t.Entries) >= maxTreeEntries {
			return nil, limit("tree: more than %d entries", maxTreeEntries)
		}
		e := Entry{Mode: mode, Name: string(name)}
		copy(e.ID[:], b[nul+1:])
		t.Entries = append(t.Entries, e)
		b = b[nul+1+len(ID{}):]
	}
	return t, nil
}

// parseMode reads an octal mode of at most seven digits whose file type is
// that of a file, a symlink, a directory or a gitlink.
func parseMode(b []byte) (Mode, error) {
	if len(b) > 7 { // more digits could wrap the uint32 into a valid-looking mode
		return 0, corrupt("tree: bad mode %q", clip(b))
	}
	var m Mode // an empty mode is 0, which valid refuses
	for _, c := range b {
		if c < '0' || c > '7' {
			return 0, corrupt("tree: bad mode %q", clip(b))
		}
		m = m<<3 | Mode(c-'0')
	}
	if !m.valid() {
		return 0, corrupt("tree: bad mode %q", clip(b))
	}
	if b[0] == '0' { // "040000", "0100644": git reads them, Encode would not write them
		return 0, noncanon("tree: zero-padded mode %q", clip(b))
	}
	return m, nil
}

func checkEntryName(name []byte) error {
	switch {
	case len(name) == 0:
		return corrupt("tree: empty entry name")
	case bytes.IndexByte(name, 0) >= 0:
		return corrupt("tree: NUL in the entry name")
	case bytes.IndexByte(name, '/') >= 0:
		return corrupt("tree: '/' in the entry name %q", clip(name))
	case string(name) == "." || string(name) == "..":
		return corrupt("tree: entry named %q", name)
	}
	return nil
}

func clip(b []byte) string {
	if len(b) > 40 {
		b = b[:40]
	}
	return string(b)
}
