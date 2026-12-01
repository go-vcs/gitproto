// Package objects decodes the four git object types from their inflated
// content, with no git binary: commits, annotated tags, trees, and the hash of
// a blob (or of any object).
//
// Formats (the pages opened for this package): the Git book chapter "Git
// Internals - Git Objects" (the `<type> <size>\0` header, the tree entry modes,
// the commit layout), gitformat-signature(5) (a tag signature is appended to the
// message; a commit signature is the multi-line "gpgsig" header whose
// continuation lines start with a space), git-cat-file(1) (the oracle in the
// tests) and git-hash-object(1).
//
// The decoders are lenient where git is (legacy tree modes such as 100664 and
// 040000, a tag without a tagger, any extra commit header) and strict where
// leniency would be unsafe (a malformed id, a name that could escape a
// directory). Strict fsck rules (entry order, ".git" spellings) are the job of
// packfile.ParseObject, which this package does not repeat. Every decoder
// refuses input larger than MaxObjectBytes and a tree of more than
// MaxTreeEntries entries, and never panics.
package objects

import (
	"fmt"
	"math"
	"strconv"

	"github.com/go-vcs/gitproto/packfile"
)

// ID is a SHA-1 object id, the type packfile uses.
type ID = packfile.ID

// Type is a git object type, the type packfile uses.
type Type = packfile.Type

// The four object types.
const (
	Commit = packfile.Commit
	Tree   = packfile.Tree
	Blob   = packfile.Blob
	Tag    = packfile.Tag
)

// Bounds. They are far above real objects and low enough that a decoder's
// memory stays within a small multiple of its input.
const (
	// MaxObjectBytes is the largest object a decoder accepts (it is also well
	// below math.MaxInt32, so a length fits an int on a 32-bit system).
	MaxObjectBytes = 64 << 20
	// MaxTreeEntries is the largest tree a decoder accepts.
	MaxTreeEntries = 1 << 20
	// MaxHeaders is the largest number of extra commit headers accepted.
	MaxHeaders = 1 << 16
)

// The bounds in force; only the tests lower them.
var (
	maxObjectBytes = MaxObjectBytes
	maxTreeEntries = MaxTreeEntries
	maxHeaders     = MaxHeaders
)

var (
	// ErrCorrupt reports malformed object content. It wraps packfile.ErrCorrupt.
	ErrCorrupt = packfile.ErrCorrupt
	// ErrLimit reports a bound exceeded. It wraps packfile.ErrLimit.
	ErrLimit = packfile.ErrLimit
)

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, a...))
}

func limit(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrLimit, fmt.Sprintf(format, a...))
}

func checkSize(n int) error {
	if n > maxObjectBytes || int64(n) > math.MaxInt32 {
		return limit("object of %d bytes exceeds %d", n, maxObjectBytes)
	}
	return nil
}

// Mode is a tree entry's file mode, as git stores it.
type Mode uint32

// File modes, as git writes them (git's own constants, cache.h).
const (
	ModeEmpty      Mode = 0
	ModeDir        Mode = 0o040000
	ModeRegular    Mode = 0o100644
	ModeDeprecated Mode = 0o100664 // written by very old git; read as ModeRegular
	ModeExecutable Mode = 0o100755
	ModeSymlink    Mode = 0o120000
	ModeSubmodule  Mode = 0o160000
)

// String returns the octal mode without leading zeros: "40000" for a
// directory, the form git writes in a tree object.
func (m Mode) String() string { return strconv.FormatUint(uint64(m), 8) }

// IsDir reports whether the entry is a subtree.
func (m Mode) IsDir() bool { return m&0o170000 == ModeDir }

// IsSubmodule reports whether the entry is a gitlink.
func (m Mode) IsSubmodule() bool { return m&0o170000 == ModeSubmodule }

// Canonical maps a legacy mode to the one git writes today, the way git's
// canon_mode does: a regular file is 100644 or 100755 by its owner-execute
// bit (100664 included), a symlink 120000, a directory 40000, a gitlink 160000.
// A mode of another kind is returned unchanged.
func (m Mode) Canonical() Mode {
	switch m & 0o170000 {
	case 0o100000:
		if m&0o100 != 0 {
			return ModeExecutable
		}
		return ModeRegular
	case 0o120000:
		return ModeSymlink
	case 0o040000:
		return ModeDir
	case 0o160000:
		return ModeSubmodule
	}
	return m
}

// parseObjectID reads the 40 lowercase hex digits of an id.
func parseObjectID(b []byte) (ID, bool) {
	id, err := packfile.ParseID(string(b))
	return id, err == nil
}
