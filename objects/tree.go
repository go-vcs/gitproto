package objects

import (
	"bytes"
	"strings"
)

// Entry is a tree entry.
type Entry struct {
	// Mode is the entry's mode as written. Legacy spellings are accepted:
	// "040000" and "40000" both give ModeDir, "100664" gives ModeDeprecated
	// (use Mode.Canonical for what git writes today).
	Mode Mode
	Name string
	ID   ID
}

// TreeObject is a decoded tree.
type TreeObject struct {
	Entries []Entry
}

// Encode returns the object content as git writes it (modes without a leading
// zero).
func (t *TreeObject) Encode() []byte {
	var b strings.Builder
	for _, e := range t.Entries {
		b.WriteString(e.Mode.String() + " " + e.Name)
		b.WriteByte(0)
		b.Write(e.ID[:])
	}
	return []byte(b.String())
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
	var m Mode
	for _, c := range b {
		if c < '0' || c > '7' {
			return 0, corrupt("tree: bad mode %q", clip(b))
		}
		m = m<<3 | Mode(c-'0')
	}
	switch m & 0o170000 {
	case 0o100000, 0o120000, 0o040000, 0o160000:
		return m, nil
	}
	return 0, corrupt("tree: bad mode %q", clip(b))
}

func checkEntryName(name []byte) error {
	switch {
	case len(name) == 0:
		return corrupt("tree: empty entry name")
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
