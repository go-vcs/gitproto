// SPDX-License-Identifier: BSD-3-Clause

// Package index parses git's index file (".git/index", signature "DIRC"),
// versions 2, 3 and 4, as documented in git's Documentation/gitformat-index.txt
// (https://git-scm.com/docs/index-format).
//
// The parser is pure bytes: it opens nothing, runs nothing and allocates in
// proportion to the entries it returns, which are counted against the file's
// size before anything is made. Every extension is skipped, never consulted
// (the cache-tree and the untracked cache are caches a forger controls); a
// split index ("link") is refused because its entries live in another file,
// and an unknown required extension is refused as git refuses it.
package index

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // the index's own trailer checksum, not a security use
	"encoding/binary"
	"errors"
	"fmt"
)

// Limits bound what Parse accepts. A field that is zero or negative means its
// DefaultLimits value, never "no bound".
type Limits struct {
	MaxEntries int // entries
	MaxPath    int // bytes of one path
	// MaxBytes bounds what the parsed entries hold in memory: every entry costs
	// len(Path)+EntryOverhead. A version 4 index stores a path as a suffix of the
	// previous one, so the entries can be far larger than the file.
	MaxBytes int64
}

// EntryOverhead is what Parse counts for an entry beyond the bytes of its path
// (the size of an Entry and a margin for the slice that holds it).
const EntryOverhead = 128

// DefaultLimits are the bounds used when Limits is the zero value.
var DefaultLimits = Limits{MaxEntries: 4 << 20, MaxPath: 4096, MaxBytes: 1 << 30}

// Index flag bits (gitformat-index).
const (
	flagAssumeValid = 0x8000
	flagExtended    = 0x4000
	flagStageMask   = 0x3000
	flagNameMask    = 0x0fff
	extSkipWorktree = 0x4000
	extIntentToAdd  = 0x2000
)

// Entry is one index record.
type Entry struct {
	Path string
	Mode uint32
	ID   [20]byte
	// Stage is 0 for a normal entry and 1..3 for an unmerged one.
	Stage uint8
	// AssumeValid is the assume-unchanged bit; SkipWorktree the extended flag of
	// that name. In both cases a git status does not look at the file, so a
	// caller that must see the file's content treats them as suspect.
	AssumeValid  bool
	SkipWorktree bool
	// IntentToAdd marks an entry added with `git add -N`: it is not in any commit.
	IntentToAdd bool
}

// Parse parses index versions 2, 3 and 4. The trailing SHA-1 must match, except
// that twenty zero bytes are accepted as git's index.skipHash writes them
// ("indicating that the computation was skipped", git-config(1)): the checksum
// guards against corruption, never against a forger who can recompute it, and a
// checksum that is present must still match. Entries must be strictly ordered by
// (path, stage).
func Parse(b []byte, lim Limits) ([]Entry, error) {
	if lim.MaxEntries <= 0 {
		lim.MaxEntries = DefaultLimits.MaxEntries
	}
	if lim.MaxPath <= 0 {
		lim.MaxPath = DefaultLimits.MaxPath
	}
	if lim.MaxBytes <= 0 {
		lim.MaxBytes = DefaultLimits.MaxBytes
	}
	if len(b) < 12+20 {
		return nil, errors.New("index: too short")
	}
	if string(b[:4]) != "DIRC" {
		return nil, errors.New("index: bad signature")
	}
	ver := binary.BigEndian.Uint32(b[4:8])
	if ver < 2 || ver > 4 {
		return nil, fmt.Errorf("index: version %d is not read", ver)
	}
	sum := sha1.Sum(b[:len(b)-20]) //nolint:gosec // see above
	if trailer := b[len(b)-20:]; !bytes.Equal(sum[:], trailer) && !bytes.Equal(trailer, make([]byte, 20)) {
		return nil, errors.New("index: trailing checksum does not match")
	}
	body := b[12 : len(b)-20]
	count := binary.BigEndian.Uint32(b[8:12])
	// An entry is at least 62 bytes: the count is checked against the file before
	// the slice is made, so a lying header costs nothing.
	if uint64(count) > uint64(lim.MaxEntries) || uint64(count)*62 > uint64(len(body)) {
		return nil, fmt.Errorf("index: %d entries (more than the file holds or %d)", count, lim.MaxEntries)
	}
	// The entries are held before any path is: the slice first, then each path.
	held := int64(count) * EntryOverhead
	if held > lim.MaxBytes {
		return nil, fmt.Errorf("index: %d entries would hold more than %d bytes (MaxBytes)", count, lim.MaxBytes)
	}
	es := make([]Entry, 0, count)
	var prev []byte
	for i := uint32(0); i < count; i++ {
		if len(body) < 62 {
			return nil, errors.New("index: truncated entry head")
		}
		var e Entry
		e.Mode = binary.BigEndian.Uint32(body[24:28])
		copy(e.ID[:], body[40:60])
		flags := uint32(binary.BigEndian.Uint16(body[60:62]))
		fixed := 62
		e.Stage = uint8(flags & flagStageMask >> 12)
		e.AssumeValid = flags&flagAssumeValid != 0
		if flags&flagExtended != 0 {
			if ver < 3 {
				return nil, errors.New("index: extended flags in a version 2 index")
			}
			if len(body) < 64 {
				return nil, errors.New("index: truncated extended flags")
			}
			ext := uint32(binary.BigEndian.Uint16(body[62:64]))
			if ext&^(extSkipWorktree|extIntentToAdd) != 0 {
				// git dies on these too ("Unknown index entry format")
				return nil, fmt.Errorf("index: unknown extended flags %#04x", ext)
			}
			fixed = 64
			e.SkipWorktree = ext&extSkipWorktree != 0
			e.IntentToAdd = ext&extIntentToAdd != 0
		}
		rest := body[fixed:]
		var path []byte
		if ver == 4 {
			strip, n, err := varint(rest)
			if err != nil {
				return nil, errors.New("index: bad path prefix varint")
			}
			if strip > uint64(len(prev)) {
				return nil, errors.New("index: path prefix longer than the previous path")
			}
			rest = rest[n:]
			nul := bytes.IndexByte(rest, 0)
			if nul < 0 {
				return nil, errors.New("index: unterminated v4 path")
			}
			if uint64(len(prev))-strip+uint64(nul) > uint64(lim.MaxPath) {
				return nil, errors.New("index: v4 path longer than the limit")
			}
			path = append(append([]byte{}, prev[:uint64(len(prev))-strip]...), rest[:nul]...)
			body = rest[nul+1:]
			prev = path
		} else {
			n := int(flags & flagNameMask)
			if n < flagNameMask {
				if len(rest) < n+1 || rest[n] != 0 {
					return nil, errors.New("index: path is not NUL-terminated at its length")
				}
			} else {
				nul := bytes.IndexByte(rest, 0)
				if nul < 0 {
					return nil, errors.New("index: unterminated long path")
				}
				n = nul
			}
			path = rest[:n]
			padded := (fixed + n + 8) &^ 7 // entry length: 1-8 NULs close it
			if padded > len(body) {
				return nil, errors.New("index: truncated entry padding")
			}
			for _, c := range body[fixed+n : padded] {
				if c != 0 {
					return nil, errors.New("index: entry padding is not NUL")
				}
			}
			body = body[padded:]
		}
		if len(path) == 0 {
			return nil, errors.New("index: empty path (git writes one for an entry of a split index, which is refused)")
		}
		if len(path) > lim.MaxPath || bytes.IndexByte(path, 0) >= 0 {
			return nil, errors.New("index: bad path")
		}
		if held += int64(len(path)); held > lim.MaxBytes {
			return nil, fmt.Errorf("index: the entries hold more than %d bytes (MaxBytes)", lim.MaxBytes)
		}
		e.Path = string(path)
		if i > 0 {
			p := es[i-1]
			if e.Path < p.Path || (e.Path == p.Path && e.Stage <= p.Stage) {
				return nil, fmt.Errorf("index: entries out of order or repeated at %q", e.Path)
			}
		}
		es = append(es, e)
	}
	// Extensions: 4-byte signature, 4-byte size, data. Optional ones (an
	// upper-case first letter) are skipped; a required one we do not know is an error.
	for len(body) > 0 {
		if len(body) < 8 {
			return nil, errors.New("index: truncated extension")
		}
		sig, size := string(body[:4]), uint64(binary.BigEndian.Uint32(body[4:8]))
		if size > uint64(len(body)-8) {
			return nil, fmt.Errorf("index: extension %q overruns the file", sig)
		}
		switch {
		case sig == "link":
			return nil, errors.New("index: a split index (link extension) is refused")
		case sig[0] < 'A' || sig[0] > 'Z':
			if sig != "sdir" {
				return nil, fmt.Errorf("index: unknown required extension %q", sig)
			}
		}
		body = body[8+size:]
	}
	return es, nil
}

// varint is git's offset encoding (decode_varint), used for v4 path prefixes.
func varint(b []byte) (uint64, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("short")
	}
	c := b[0]
	v := uint64(c & 0x7f)
	n := 1
	for c&0x80 != 0 {
		if n >= len(b) || n > 8 {
			return 0, 0, errors.New("short")
		}
		c = b[n]
		n++
		v = (v+1)<<7 | uint64(c&0x7f)
	}
	return v, n, nil
}
