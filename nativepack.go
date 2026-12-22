package gitproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-vcs/gitproto/internal/packwrite"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// nativePackRecheck bounds how stale a pack file the native writer may still read.
const nativePackRecheck = 50 * time.Millisecond

// Native pack writing (internal/packwrite), with git pack-objects as the
// fallback. WritePack runs the native writer first and runs git, unchanged,
// when the native one declines. Every decision to fall back is taken BEFORE the
// first byte reaches the caller's writer (the pack header carries the object
// count, and a response cannot be restarted under another writer): after that,
// an error is an error, which serveFetch sends on side-band 3.
//
// Git runs instead when:
//
//   - NoNativePack or NoNativeObjects is set;
//   - the repository has alternates, a grafts file, a shallow file, a
//     promisor remote (the config names one, or objects/pack holds a .promisor
//     file), or the native store cannot open (odb refuses what it does not
//     read);
//   - the plan is refused (packwrite.ErrRefused: a missing or corrupt object, a
//     bound of Limits, a delta chain the writer cannot walk) or fails for
//     any reason other than the caller's context;
//   - the plan would reuse fewer than packwrite's MinReuseRatio (0.5) of the
//     bytes it writes AND a git binary is available: then git, which searches
//     for deltas, writes the smaller pack. Without git the native pack is
//     served whatever its ratio, since a correct larger pack beats a failed
//     fetch.
//
// PackThreads only feeds git (--threads): the native writer is single-threaded
// and bounded by MaxPackWriters instead.

// errPackFallback says the native pack writer declined before writing a byte.
var errPackFallback = errors.New("gitproto: native pack writing declined")

// packSlotsInit guards the lazy creation of GitRepo.packSlots.
var packSlotsInit sync.Mutex

// acquirePackWriter takes a slot, waiting for one only as long as ctx lives.
// The size is fixed on first use: MaxPackWriters, else GOMAXPROCS.
func (g *GitRepo) acquirePackWriter(ctx context.Context) (release func(), err error) {
	packSlotsInit.Lock()
	if g.packSlots == nil {
		n := g.MaxPackWriters
		if n <= 0 {
			n = runtime.GOMAXPROCS(0)
		}
		g.packSlots = make(chan struct{}, n)
	}
	ch := g.packSlots
	packSlotsInit.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// gitAvailable reports whether the configured git binary can be started.
func (g *GitRepo) gitAvailable() bool {
	bin := g.Git
	if bin == "" {
		bin = "git"
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

// nativePackBlocked reports whether the repository has something the native
// reader does not honour (or the store was opened before it appeared), which
// git must decide.
func (g *GitRepo) nativePackBlocked() bool {
	// NoNativeObjects and the config refusal (a promisor remote, a partial clone,
	// a remote helper) are storeHolder.get's: it answers nil and git decides.
	if g.NoNativePack {
		return true
	}
	// A directory that is not a git one gives no od: the paths below are then
	// relative and name nothing, and storeHolder.get cannot open a store there
	// (nil, so git decides and refuses).
	od, _ := g.objectsDir()
	common := filepath.Dir(od)
	for _, p := range []string{
		filepath.Join(od, "info", "alternates"),
		filepath.Join(od, "info", "grafts"),
		filepath.Join(common, "info", "grafts"),
		filepath.Join(common, "shallow"),
		filepath.Join(g.Dir, "shallow"),
	} {
		if _, err := os.Lstat(p); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true // present, or not provably absent
		}
	}
	if m, err := filepath.Glob(filepath.Join(od, "pack", "*.promisor")); err != nil || len(m) > 0 {
		return true
	}
	return false
}

// writePackNative tries the native writer. done is false, with nothing written
// to w, when git must write the pack (it then also reports an invalid id or an
// alternates refusal, as before); otherwise err is the native result.
func (g *GitRepo) writePackNative(ctx context.Context, req PackRequest, w io.Writer) (done bool, err error) {
	err = g.packNative(ctx, req, w)
	if errors.Is(err, errPackFallback) {
		return false, nil
	}
	return true, err
}

// parseIDs parses object names, refusing the first that is not one.
func parseIDs(ids []string) ([]packfile.ID, error) {
	out := make([]packfile.ID, 0, len(ids))
	for _, s := range ids {
		v, err := packfile.ParseID(s)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// declined is the answer when the native writer cannot go on before a byte is
// written: the caller's context error when that context has ended (git would
// only fail the same way), else errPackFallback carrying the cause.
func declined(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("%w: %v", errPackFallback, cause)
}

// packNative writes the pack natively. It returns errPackFallback, having
// written nothing to w, when git must write it instead.
func (g *GitRepo) packNative(ctx context.Context, req PackRequest, w io.Writer) error {
	if g.nativePackBlocked() {
		return errPackFallback
	}
	rq := packwrite.Request{Thin: req.Thin, OfsDelta: req.OfsDelta, IncludeTag: req.IncludeTag}
	var err error
	if rq.Want, err = parseIDs(req.Wants); err != nil {
		return errPackFallback // the git path names the id
	}
	if rq.Have, err = parseIDs(req.Common); err != nil {
		return errPackFallback
	}
	// The CRC32 of every reused entry is checked against the idx; the zlib
	// stream inside is not inflated, as git's own pack-objects does not either
	// (the receiver inflates and hashes every object it takes).
	rq.Limits.SkipStreamCheck = true
	hasGit := g.gitAvailable()
	if !hasGit {
		rq.Limits.MinReuseRatio = -1 // no git to fall back to: serve whatever the ratio
	}
	release, err := g.acquirePackWriter(ctx)
	if err != nil {
		return err
	}
	defer release()

	// The open of the store loads every pack index: under GitTimeout, as for the
	// native reads of peel.go.
	octx, cancel := g.bound(ctx)
	h := &storeHolder{g: g, r: g.Repo}
	s := h.get(octx)
	cancel()
	if s == nil {
		return declined(ctx, errors.New("object store not readable natively"))
	}
	if req.IncludeTag {
		refs, err := g.Refs(ctx)
		if err != nil {
			return declined(ctx, err)
		}
		type pair struct{ tag, peeled packfile.ID }
		var tags []pair
		for _, r := range refs {
			if r.Peeled == "" || !strings.HasPrefix(r.Name, "refs/tags/") {
				continue
			}
			// Refs listed these ids as object names; a malformed one parses to the
			// zero id, which names no object of the plan and so tags nothing.
			t, _ := packfile.ParseID(r.ID)
			p, _ := packfile.ParseID(r.Peeled)
			tags = append(tags, pair{t, p})
		}
		rq.TagRefs = func(yield func(tag, peeled packfile.ID) bool) {
			for _, t := range tags {
				if !yield(t.tag, t.peeled) {
					return
				}
			}
		}
	}
	// A plan looks an object up once per object: look at each pack file at most
	// once in nativePackRecheck, not at every lookup (see odb.WithPackRecheck).
	ctx = odb.WithPackRecheck(ctx, nativePackRecheck)
	if !g.NoCommitGraph && !g.commitGraphDisabled() {
		od, _ := g.objectsDir()
		if cg := g.nativeStore().graph.get(od); cg != nil {
			rq.CommitInfo = commitInfo(cg)
		}
	}
	plan, err := packwrite.NewPlan(ctx, s, rq)
	if err != nil {
		return declined(ctx, err)
	}
	// From here on nothing falls back: the first byte may be written.
	_, err = plan.Write(ctx, w)
	return err
}
