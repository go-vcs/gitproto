// Package packfile reads a pack stream as git-receive-pack does and builds
// the pack and its version 2 index: the equivalent of
// `git index-pack --stdin --strict --fix-thin`, bounded.
//
// Formats: gitformat-pack(5) (object entry header, OFS_DELTA and REF_DELTA,
// delta instructions, idx v2, trailer). Every object id is recomputed from the
// inflated content; nothing the client says about an id is believed. Every
// resource is bounded by Limits and each bound is refused with ErrLimit.
package packfile

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"
)

// ID is a SHA-1 object id.
type ID [sha1.Size]byte

// String returns the 40 lowercase hex digits.
func (id ID) String() string { return hex.EncodeToString(id[:]) }

// ParseID parses 40 lowercase hex digits.
func ParseID(s string) (ID, error) {
	var id ID
	if len(s) != 40 {
		return id, fmt.Errorf("packfile: object id %q is not 40 hex digits", s)
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return id, fmt.Errorf("packfile: object id %q is not lowercase hex", s)
		}
	}
	hex.Decode(id[:], []byte(s)) // cannot fail: the digits were checked above
	return id, nil
}

// Type is a git object type.
type Type uint8

// The four object types, numbered as in the pack format.
const (
	Commit Type = 1
	Tree   Type = 2
	Blob   Type = 3
	Tag    Type = 4
)

func (t Type) String() string {
	switch t {
	case Commit:
		return "commit"
	case Tree:
		return "tree"
	case Blob:
		return "blob"
	case Tag:
		return "tag"
	}
	return fmt.Sprintf("type(%d)", uint8(t))
}

// Pack entry types that are not objects.
const (
	typeOfsDelta = 6
	typeRefDelta = 7
)

// Refusals. All are wrapped with %w and a precise message.
var (
	// ErrLimit: a configured bound was exceeded.
	ErrLimit = errors.New("packfile: limit exceeded")
	// ErrCorrupt: the stream is not a valid pack, or an object is invalid.
	ErrCorrupt = errors.New("packfile: corrupt pack")
	// ErrMissingBase: a delta's base is neither in the pack nor in the store.
	ErrMissingBase = errors.New("packfile: unresolved delta base")
	// ErrBusy: a Result is in use by another call (Walk, a connectivity
	// check): they share the push's budget, which is not for concurrent use.
	ErrBusy = errors.New("packfile: result in use by another call")
)

func limitErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrLimit, fmt.Sprintf(format, a...))
}

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, a...))
}

// Limits bound what one pack may cost. A zero field means the default; a
// negative one is refused by Validate.
type Limits struct {
	// MaxObjects bounds the object count the header may announce.
	MaxObjects int
	// MaxPackBytes bounds the bytes read from the stream.
	MaxPackBytes int64
	// MaxObjectBytes bounds one object's inflated size, and one delta
	// payload's, and one delta result. It is at most math.MaxInt32.
	MaxObjectBytes int
	// MaxTotalBytes bounds the work of one call: every byte inflated (entries
	// and delta streams, in both passes), every delta result produced and
	// every thin base read from the store, and every byte a Walk produces.
	// Left at zero it is autoFloor plus 256 times the bytes received so far
	// (never more than the formula of MaxPackBytes).
	MaxTotalBytes int64
	// MaxDeltaDepth bounds a delta chain.
	MaxDeltaDepth int
	// MaxLiveBytes bounds what one call holds in memory at once, in bytes:
	// the entry, id, link and index tables, the scratch buffer, delta
	// streams, delta results and bases, and the resolver's stack, one frame
	// per delta level). A fixed overhead of under 1 MiB (the stream buffer
	// and the inflater's window) is on top of it. Left at zero it is
	// autoFloor plus 32 times the bytes received so far (never more than the
	// formula of MaxPackBytes).
	MaxLiveBytes int64
	// MaxLinks bounds the references (tree entries, parents, tag targets)
	// collected for the connectivity check. A link is 41 bytes (the referrer,
	// the target and the required type), charged to MaxLiveBytes: a table at
	// the default 4 Mi links is 164 MiB, 246 MiB while it doubles.
	MaxLinks int
	// MaxQuarantineBytes bounds what the call writes to its directory: the
	// pack as received plus the thin bases appended to it (a few bytes of
	// delta can name a base of any size in the store, and the base is written
	// whole), and the idx. Left at zero the pack file has autoFloor plus 9
	// times the bytes received so far, at most twice MaxPackBytes, and the idx
	// a counter of its own, the size of the idx of min(twice MaxObjects, twice
	// MaxPackBytes / 9) objects (8 + 1024 + 28 per object + 8 per offset past
	// 2 GiB + 40 bytes: a pack object takes at least 9 bytes), so that the
	// idx's room cannot be spent on thin bases; the field then reads as the
	// sum. A thin base above twice MaxPackBytes needs it set, as one number
	// for both.
	MaxQuarantineBytes int64
	// Timeout bounds the whole call, on top of the context's deadline. It is
	// the deadline of the push: Result.Walk and the connectivity checks run
	// under the same one, which starts when Index starts.
	Timeout time.Duration

	// auto records which of the limits above were left at zero and so follow
	// the bytes received (see autoFloor); withDefaults sets it.
	auto uint8
	// idxRoom is the idx's own part of an automatic MaxQuarantineBytes
	// (autoIdxRoom); withDefaults sets it with autoDisk.
	idxRoom int64
}

// DefaultLimits are used for every zero field of Limits.
var DefaultLimits = Limits{
	MaxObjects:     2_000_000,
	MaxPackBytes:   2 << 30,
	MaxObjectBytes: 128 << 20,
	MaxTotalBytes:  4 << 30,
	MaxDeltaDepth:  4095,
	MaxLiveBytes:   512 << 20,
	MaxLinks:       4 << 20,
	Timeout:        10 * time.Minute,
}

// Default budgets as a function of MaxPackBytes: MaxTotalBytes is
// totalPerPackByte times it and MaxLiveBytes is 1/liveDivisor of it, each with
// a floor for small packs. At the default MaxPackBytes (2 GiB) they are the
// DefaultLimits values (4 GiB and 512 MiB).
const (
	totalPerPackByte = 2
	liveDivisor      = 4
	minTotalBytes    = 256 << 20
	minLiveBytes     = 64 << 20
)

// A limit left at zero is a budget that grows with the bytes RECEIVED, computed
// at every charge: autoFloor plus K times the bytes read so far, never more than
// the formula of MaxPackBytes above (the most a pack of that size may use).
// The constants, and where they come from:
//
//   - autoFloor, 8 MiB: the one constant that does not scale. It is what a push
//     of a few hundred bytes may read from the repository, hold and write: a thin
//     base (a few bytes of delta name a base of any size, and git's index-pack
//     --fix-thin copies the whole base into the pack with no bound but the
//     disk) above it is refused unless the caller sets MaxTotalBytes,
//     MaxLiveBytes and MaxQuarantineBytes itself, which is the decision of
//     whoever knows the repository.
//   - autoTotalK, 256: real packs measured by TestCalibrateBudgetRatios (65 to
//     705 MB, from this machine's clones) cost 1.6 to 28.4 times their size
//     inflated by Index, and as much again by one Walk (26.3 for the worst),
//     so 256 is 4.7 times the worst Index plus Walk of the sample, and a zlib
//     bomb (about 1000:1) is still cut at a quarter of its ratio.
//   - autoLiveK, 32: the peak held was 1.135 times the pack on real packs (one
//     large object in a pack of 65 MB), 0.012 to 0.195 for the others, but the
//     tables cost about 241 bytes per object whatever its size, and the smallest
//     entry a pack can hold (an empty blob: a header byte and an 8-byte zlib
//     stream) is 9 bytes, so 241/9 = 26.8 times the pack is the worst case (200,000
//     tiny objects: 3.69 MB received, 48.2 MB peak, 13.1 times); 32 covers it.
//   - autoDiskK, 8: on top of the pack itself, the quarantine gets 8 times the
//     received bytes for appended bases (compressed in the pack, so a base the
//     size of the push costs about its own size); more is refused as above.
//
// A single object that inflates to more than autoFloor + K times what was
// received before its header is refused too (the charge is made before the
// inflate): a legitimate 100 MiB zero-filled file needs explicit limits.
const (
	autoFloor  = 8 << 20
	autoTotalK = 256
	autoLiveK  = 32
	autoDiskK  = 8
)

// The bits of Limits.auto.
const (
	autoTotal uint8 = 1 << iota
	autoLive
	autoDisk
)

// mulSat is a*k, saturating at MaxInt64.
func mulSat(a, k int64) int64 {
	if a > math.MaxInt64/k {
		return math.MaxInt64
	}
	return a * k
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits
	if l.MaxObjects == 0 {
		l.MaxObjects = d.MaxObjects
	}
	if l.MaxPackBytes == 0 {
		l.MaxPackBytes = d.MaxPackBytes
	}
	if l.MaxObjectBytes == 0 {
		l.MaxObjectBytes = d.MaxObjectBytes
	}
	// The work and memory budgets follow the input the caller accepts, not a
	// constant: a deployment that allows a larger pack gets proportionally larger
	// budgets, so a legitimate large pack is never refused by a fixed number.
	if l.MaxTotalBytes == 0 {
		l.MaxTotalBytes = max(minTotalBytes, mulSat(l.MaxPackBytes, totalPerPackByte))
		l.auto |= autoTotal
	}
	if l.MaxDeltaDepth == 0 {
		l.MaxDeltaDepth = d.MaxDeltaDepth
	}
	if l.MaxLiveBytes == 0 {
		l.MaxLiveBytes = max(minLiveBytes, l.MaxPackBytes/liveDivisor)
		l.auto |= autoLive
	}
	if l.MaxLinks == 0 {
		l.MaxLinks = d.MaxLinks
	}
	if l.MaxQuarantineBytes == 0 {
		l.MaxQuarantineBytes = autoQuarantineCap(l)
		l.idxRoom = autoIdxRoom(l)
		l.auto |= autoDisk
	}
	if l.Timeout == 0 {
		l.Timeout = d.Timeout
	}
	return l
}

// Validate refuses negative limits and a MaxObjectBytes above MaxInt32 (sizes
// are held in 32 bits).
func (l Limits) Validate() error {
	if l.MaxObjects < 0 || l.MaxPackBytes < 0 || l.MaxObjectBytes < 0 || l.MaxTotalBytes < 0 ||
		l.MaxDeltaDepth < 0 || l.MaxLiveBytes < 0 || l.MaxLinks < 0 || l.MaxQuarantineBytes < 0 || l.Timeout < 0 {
		return errors.New("packfile: negative limit")
	}
	if int64(l.MaxObjectBytes) > math.MaxInt32 {
		return errors.New("packfile: MaxObjectBytes above 2 GiB")
	}
	// Entries are indexed in 32 bits, and a thin pack appends at most one base
	// per received delta: twice the announced count must fit.
	if int64(l.MaxObjects) > math.MaxInt32/2 {
		return errors.New("packfile: MaxObjects above 1073741823")
	}
	return nil
}

// Store is the object store a thin pack is completed from, and the one the
// connectivity check asks about objects that are not in the pack.
//
// Invariant the caller guarantees: an object a Store reports present has its
// whole closure present (a store only ever installs complete packs).
//
// Every method takes the context of the call that asks: an implementation that
// can block (a disk, a network) must return when ctx ends, with ctx.Err().
type Store interface {
	// Type returns the type of the object, and whether it is present.
	Type(ctx context.Context, id ID) (Type, bool, error)
	// Read returns the object's content. It must not return more than max
	// bytes: a larger object is an error. A missing object is an error
	// wrapping ErrNotFound.
	Read(ctx context.Context, id ID, max int) (Type, []byte, error)
}

// ErrNotFound is returned by Store.Read for an absent object.
var ErrNotFound = errors.New("packfile: object not found")
