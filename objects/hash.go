package objects

import (
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"

	"github.com/pjbgf/sha1cd"

	"github.com/go-vcs/gitproto/packfile"
)

// Algo names an object hash algorithm. Only SHA-1 exists today; ID is the
// 20-byte packfile.ID, so adding SHA-256 means a wider id type next to it, not a
// change to the callers that name an Algo.
type Algo uint8

// SHA1 is git's default object format.
const SHA1 Algo = 1

func (a Algo) String() string {
	if a == SHA1 {
		return "sha1"
	}
	return fmt.Sprintf("algo(%d)", uint8(a))
}

// ErrAlgo reports an algorithm this package does not implement.
var ErrAlgo = errors.New("objects: unsupported hash algorithm")

// ErrType reports a hash requested for a type that is not commit, tree, blob or
// tag: git has no such object, and hashing it under a made-up header would give
// an id nothing can read back.
var ErrType = errors.New("objects: unknown object type")

// ErrSize reports a Hasher that received other than the declared size, or a
// declared size below zero.
var ErrSize = errors.New("objects: hashed bytes differ from the declared size")

// ObjectHeader returns "<type> <size>\0", the prefix git hashes before the
// content. It refuses a type that is not commit, tree, blob or tag (ErrType) and
// a negative size (ErrSize).
func ObjectHeader(t Type, size int64) ([]byte, error) {
	switch t {
	case Commit, Tree, Blob, Tag:
	default:
		return nil, fmt.Errorf("%w: %d", ErrType, uint8(t))
	}
	if size < 0 {
		return nil, fmt.Errorf("%w: negative size %d", ErrSize, size)
	}
	b := make([]byte, 0, 24)
	b = append(b, t.String()...)
	b = append(b, ' ')
	b = strconv.AppendInt(b, size, 10)
	return append(b, 0), nil
}

// Hasher computes an object id from a stream whose size is known up front, as
// `git hash-object` does for a file. It detects the SHA-1 collision attack the
// way git does (SHA-1DC, github.com/pjbgf/sha1cd).
type Hasher struct {
	h    hash.Hash
	want int64
	got  int64
}

// newSHA1 is a variable only so that a test can stand a hash that reports a
// collision: no real colliding input is committed.
var newSHA1 = func() hash.Hash { return sha1cd.New() }

var _ io.Writer = (*Hasher)(nil)

// NewHasher starts the hash of an object of type t and size bytes.
func NewHasher(a Algo, t Type, size int64) (*Hasher, error) {
	if a != SHA1 {
		return nil, ErrAlgo
	}
	hdr, err := ObjectHeader(t, size)
	if err != nil {
		return nil, err
	}
	h := newSHA1()
	h.Write(hdr)
	return &Hasher{h: h, want: size}, nil
}

// Write adds content. It never fails; Sum checks the total.
func (h *Hasher) Write(p []byte) (int, error) {
	h.got += int64(len(p))
	return h.h.Write(p)
}

// Sum returns the id, ErrSize when the bytes written are not the declared size,
// and packfile.ErrCollision when the input carried a collision attack's mark.
func (h *Hasher) Sum() (ID, error) {
	var id ID
	if h.got != h.want {
		return id, fmt.Errorf("%w: wrote %d, declared %d", ErrSize, h.got, h.want)
	}
	sum, collision := h.h.(interface {
		CollisionResistantSum([]byte) ([]byte, bool)
	}).CollisionResistantSum(nil)
	if collision {
		return id, packfile.ErrCollision
	}
	copy(id[:], sum)
	return id, nil
}

// ComputeHash returns the id of an object: the hash of "<type> <len>\0" and
// data. For a blob it is what `git hash-object` prints.
func ComputeHash(a Algo, t Type, data []byte) (ID, error) {
	h, err := NewHasher(a, t, int64(len(data)))
	if err != nil {
		return ID{}, err
	}
	h.Write(data)
	return h.Sum()
}
