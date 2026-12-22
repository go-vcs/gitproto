// Package packwrite writes a pack file for a fetch: it walks the objects a
// client wants and does not have (git's rev-list --objects), then copies the
// stored bytes of the objects that are already packed (git's pack-objects
// reuse) and deflates the others.
//
// Planning and writing are separate: NewPlan does all the reading that can
// fail for a reason of policy (a missing object, a limit, a delta chain that goes round), so
// that every refusal happens before the first byte reaches the client; Write
// then streams the pack. What can still fail while writing, after the first
// byte and with no trailer written, when it is too late to let git do it:
//   - damage found in a stored entry (its CRC32, its zlib stream), reported as
//     packfile.ErrCorrupt;
//   - an object to deflate that the Source no longer reads: removed since, or
//     over a limit of the Source on the bytes of an object or of a delta chain
//     that is lower than the plan's (the plan asks the Source to walk these
//     chains, not to inflate them);
//   - a pack that arrived since the plan, when the Source now reads objects
//     through longer chains in it and they need more than MaxDeltaWork,
//     reported as packfile.ErrLimit;
//   - the context. Neither the plan nor the limits bound the time taken: the
//     caller gives both calls a context with a deadline.
//
// The package has no delta search: an object that is not stored as a delta
// the plan can keep is written whole.
package packwrite

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// ErrRefused wraps every reason NewPlan declines to build a pack: the caller is
// expected to fall back to git (or to answer an error), not to retry.
var ErrRefused = errors.New("packwrite: refused")

// Source is the object store a plan reads. *odb.Store implements it.
type Source interface {
	// Locate says how an object is stored. The plan closes the Entries it gets.
	Locate(ctx context.Context, id packfile.ID) (*odb.Entry, error)
	// Base is the entry that Read and Type go to next when they resolve e, an
	// Entry of Locate or Base that is a delta and is still open. It is not always
	// the one Locate gives for the same object: see odb.Store.Base.
	Base(ctx context.Context, e *odb.Entry) (*odb.Entry, error)
	// Read returns an object, refusing one larger than max.
	Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error)
	// ReadWithin is Read that takes the cost of the chain it resolves off *work,
	// counted as for MaxDeltaWork, and refuses with packfile.ErrLimit what does
	// not fit: see odb.Store.ReadWithin.
	ReadWithin(ctx context.Context, id packfile.ID, max int, work *int64) (packfile.Type, []byte, error)
	// Type returns the type of an object (a delta is resolved).
	Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error)
}

// lender is a Source that can lend the bytes it holds in a cache: see
// odb.Store.ReadLent. The planner uses it, and only the planner: what it reads
// it parses and never modifies, and nothing it reads is written to the pack.
type lender interface {
	ReadLent(ctx context.Context, id packfile.ID, max int, work *int64) (packfile.Type, []byte, error)
}

// Limits bounds a plan. A zero field means its default; a negative one is
// refused, except MinReuseRatio where it means "no minimum".
type Limits struct {
	// MaxObjects bounds the objects of the pack (default 5,000,000).
	MaxObjects int
	// MaxPlanBytes bounds the memory the plan may use, estimated from a fixed
	// cost per object (default 512 MiB).
	MaxPlanBytes int64
	// MaxDeltaDepth is the longest delta chain written (default 50); an object
	// deeper than that is written whole.
	MaxDeltaDepth int
	// MaxObjectBytes bounds an object read to be deflated, or a commit, tag or
	// tree read to be parsed (default 16 MiB).
	MaxObjectBytes int
	// MaxDeltaWork bounds the work of resolving the stored deltas the plan has
	// to materialise (default 1 GiB): for each, the bytes of every delta and
	// every result along its chain, down to the object stored whole, and 64
	// more for each link. NewPlan refuses a plan over it; Write stops at it too,
	// in case the chains changed since.
	MaxDeltaWork int64
	// MinReuseRatio is the share of the pack's bytes that must come from
	// stored entries (default 0.5). Below it NewPlan refuses, so that the
	// caller can let git write the pack. A negative value disables the check.
	MinReuseRatio float64
	// SkipStreamCheck turns off the check that a reused entry's zlib stream
	// is valid and inflates to the size its header states; the CRC32 check
	// stays. It saves the inflation of every reused entry. What the CRC32
	// covers is then copied as it is: an entry stored with bytes after the end
	// of its stream makes a pack the client refuses.
	SkipStreamCheck bool
}

const (
	defMaxObjects     = 5_000_000
	defMaxPlanBytes   = 512 << 20
	defMaxDeltaDepth  = 50
	defMaxObjectBytes = 16 << 20
	defMaxDeltaWork   = 1 << 30
	defMinReuseRatio  = 0.5
	maxDeltaDepthCap  = 4095
)

func (l Limits) norm() (Limits, error) {
	if l.MaxObjects < 0 || l.MaxPlanBytes < 0 || l.MaxDeltaDepth < 0 || l.MaxObjectBytes < 0 || l.MaxDeltaWork < 0 {
		return l, fmt.Errorf("%w: a negative limit", ErrRefused)
	}
	if l.MinReuseRatio > 1 {
		return l, fmt.Errorf("%w: MinReuseRatio above 1", ErrRefused)
	}
	if l.MaxObjects == 0 {
		l.MaxObjects = defMaxObjects
	}
	if l.MaxObjects > 1<<30 {
		l.MaxObjects = 1 << 30
	}
	if l.MaxPlanBytes == 0 {
		l.MaxPlanBytes = defMaxPlanBytes
	}
	if l.MaxDeltaDepth == 0 {
		l.MaxDeltaDepth = defMaxDeltaDepth
	}
	if l.MaxDeltaDepth > maxDeltaDepthCap {
		l.MaxDeltaDepth = maxDeltaDepthCap
	}
	if l.MaxObjectBytes == 0 {
		l.MaxObjectBytes = defMaxObjectBytes
	}
	if l.MaxDeltaWork == 0 {
		l.MaxDeltaWork = defMaxDeltaWork
	}
	if l.MinReuseRatio == 0 {
		l.MinReuseRatio = defMinReuseRatio
	}
	return l, nil
}

// Request says which objects the pack carries.
type Request struct {
	// Want are the objects the client asked for: commits, tags, trees or blobs.
	Want []packfile.ID
	// Have are the objects the client has; whatever they reach is left out.
	Have []packfile.ID
	// Thin lets a delta use, as its base, an object the client has (an object
	// reachable from Have): the pack is then not self-contained.
	Thin bool
	// OfsDelta lets a delta name its base by offset (the ofs-delta capability);
	// without it every delta names its base by id.
	OfsDelta bool
	// IncludeTag adds the annotated tags that TagRefs yields when what they
	// peel to is in the pack (the include-tag capability).
	IncludeTag bool
	// TagRefs yields (tag, peeled) for every annotated tag ref: the tag object
	// and the object at the end of its chain. Used with IncludeTag.
	TagRefs func(yield func(tag, peeled packfile.ID) bool)
	Limits  Limits
	// CommitInfo, when set, yields a commit's root tree, parents and committer
	// time without reading the commit (a commit-graph). It is trusted as git
	// trusts its own graph, except that the planner reads the commits the walk
	// starts from (wants, haves) and the ones that bound what the client has,
	// and walks again without CommitInfo if one disagrees; a false answer
	// deeper in the history is not detected. ok false sends the walk to the
	// object store for that commit.
	CommitInfo func(id packfile.ID) (tree packfile.ID, parents []packfile.ID, when int64, ok bool)

	// parseHaveTree is a test seam, see Plan.parseHaveTree.
	parseHaveTree func(packfile.Type, []byte) ([]packfile.Link, error)
}

// Stats describes a plan; Bytes is set once Write has finished.
type Stats struct {
	Objects, Commits, Trees, Blobs, Tags int
	// Reused counts the objects copied from stored bytes (ReusedDelta of them
	// deltas, ThinRef of those with a base outside the pack); Materialised
	// counts the others, which are inflated and deflated again.
	Reused, ReusedDelta, ThinRef, Materialised int
	ReusedBytes                                int64 // stored bytes copied, header included
	MaterialisedBytes                          int64 // size of the objects deflated again
	Bytes                                      int64 // bytes written, trailer included
}
