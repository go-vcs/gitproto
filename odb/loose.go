package odb

import (
	"context"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"strconv"

	"github.com/go-vcs/gitproto/packfile"
	"github.com/pjbgf/sha1cd"
)

// maxLooseHeader is the room a loose header gets: the longest type name
// ("commit"), a space, ten digits (MaxInt32) and the NUL.
const maxLooseHeader = 6 + 1 + 10 + 1

func loosePath(id packfile.ID) string {
	h := id.String()
	return h[:2] + "/" + h[2:]
}

// openLoose opens the loose object file. A missing file is (nil, nil). Only a
// regular file is read (see openRegular): a symlink, a FIFO or a directory in
// place of the object file is refused, not followed, and a fan-out directory
// that is a symlink out of the objects directory is refused too (one that
// stays inside it is followed).
func (s *Store) openLoose(id packfile.ID) (*os.File, error) {
	f, _, err := openRegular(s.root, loosePath(id), "loose object "+id.String())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// parseLooseHeader parses "<type> <len>\0" strictly: one of the four type
// names, one space, a decimal length without sign, leading zero or more than
// MaxInt32, then NUL. It returns the type, the length and the header's size.
func parseLooseHeader(b []byte) (packfile.Type, uint64, int, error) {
	nul := -1
	for i, c := range b {
		if c == 0 {
			nul = i
			break
		}
	}
	if nul < 0 {
		return 0, 0, 0, corrupt("loose object header has no NUL within %d bytes", len(b))
	}
	sp := -1
	for i := 0; i < nul; i++ {
		if b[i] == ' ' {
			sp = i
			break
		}
	}
	if sp < 0 {
		return 0, 0, 0, corrupt("loose object header has no space")
	}
	var t packfile.Type
	switch string(b[:sp]) {
	case "commit":
		t = packfile.Commit
	case "tree":
		t = packfile.Tree
	case "blob":
		t = packfile.Blob
	case "tag":
		t = packfile.Tag
	default:
		return 0, 0, 0, corrupt("loose object type %q", b[:sp])
	}
	digits := b[sp+1 : nul]
	if len(digits) == 0 || len(digits) > 10 || len(digits) > 1 && digits[0] == '0' {
		return 0, 0, 0, corrupt("loose object length %q", digits)
	}
	var n uint64
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, 0, 0, corrupt("loose object length %q", digits)
		}
		n = n*10 + uint64(c-'0')
	}
	if n > 1<<31-1 {
		return 0, 0, 0, limitf("loose object declares %d bytes", n)
	}
	return t, n, nul + 1, nil
}

// decodeLoose reads one loose object from its zlib stream. With headerOnly it
// returns after the header (the type is all Type needs). Otherwise it refuses a
// declared length above max, a stream that does not inflate to exactly the
// declared length, and an object whose SHA-1 (collision-detecting, as git) is
// not id.
func (s *Store) decodeLoose(ctx context.Context, r io.Reader, id packfile.ID, max int, b *budget, headerOnly bool) (packfile.Type, []byte, error) {
	// Until the header says how long the object is, the stream may use 64 KiB
	// of file; then the declared size sets the bound (compressedBound).
	g := &guard{ctx: ctx, r: r, left: 64 << 10}
	in, err := newInflater(ctx, g)
	if err != nil {
		return 0, nil, err
	}
	defer in.release()
	var hdr [maxLooseHeader]byte
	n, err := io.ReadFull(in.zr, hdr[:])
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		if p := passErr(ctx, err); p != nil {
			return 0, nil, p
		}
		return 0, nil, corrupt("loose object %s: %v", id, err)
	}
	t, size, hl, err := parseLooseHeader(hdr[:n])
	if err != nil {
		return 0, nil, err
	}
	if headerOnly {
		return t, nil, nil
	}
	if size > uint64(max) {
		return 0, nil, limitf("object %s is %d bytes, bound is %d", id, size, max)
	}
	prefix := hdr[hl:n]
	if uint64(len(prefix)) > size {
		return 0, nil, corrupt("loose object %s has more than its declared %d bytes", id, size)
	}
	if err := b.take(size); err != nil {
		return 0, nil, err
	}
	g.left += compressedBound(size)
	body, err := readExact(ctx, in.zr, prefix, size-uint64(len(prefix)))
	if err != nil {
		return 0, nil, err
	}
	got, err := hashObject(t, body)
	if err != nil {
		return 0, nil, err
	}
	if got != id {
		return 0, nil, corrupt("loose object %s hashes to %s", id, got)
	}
	return t, body, nil
}

// newSHA1 is a variable only so that a test can stand a hash that reports a
// collision (no real colliding input is committed).
var newSHA1 = func() hash.Hash { return sha1cd.New() }

// hashObject is the object id of (t, data), computed with SHA-1DC as git is.
func hashObject(t packfile.Type, data []byte) (packfile.ID, error) {
	var id packfile.ID
	h := newSHA1()
	h.Write([]byte(t.String() + " " + strconv.Itoa(len(data)) + "\x00"))
	h.Write(data)
	sum, collision := h.(interface {
		CollisionResistantSum([]byte) ([]byte, bool)
	}).CollisionResistantSum(nil)
	if collision {
		return id, packfile.ErrCollision
	}
	copy(id[:], sum)
	return id, nil
}

// readLoose returns (_, _, false, nil) when there is no loose file for id.
func (s *Store) readLoose(ctx context.Context, id packfile.ID, max int, b *budget, headerOnly bool) (packfile.Type, []byte, bool, error) {
	f, err := s.openLoose(id)
	if err != nil || f == nil {
		return 0, nil, false, err
	}
	defer f.Close()
	t, data, err := s.decodeLoose(ctx, f, id, max, b, headerOnly)
	return t, data, true, err
}
