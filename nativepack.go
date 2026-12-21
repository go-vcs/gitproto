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

	"github.com/go-vcs/gitproto/internal/packwrite"
	"github.com/go-vcs/gitproto/packfile"
)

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
	if g.NoNativePack || g.NoNativeObjects {
		return true
	}
	if g.checkConfig() != nil {
		return true // a promisor remote, a partial clone, a remote helper: git refuses
	}
	od, err := g.objectsDir()
	if err != nil {
		return true
	}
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
	if g.NoNativePack || g.NoNativeObjects {
		return false, nil
	}
	for _, id := range append(append([]string(nil), req.Wants...), req.Common...) {
		if !ValidOID(id) {
			return false, nil // the git path names the id
		}
	}
	if g.checkAlternates() != nil {
		return false, nil // the git path refuses it
	}
	err = g.packNative(ctx, req, w)
	if errors.Is(err, errPackFallback) {
		return false, nil
	}
	return true, err
}

// packNative writes the pack natively. It returns errPackFallback, having
// written nothing to w, when git must write it instead.
func (g *GitRepo) packNative(ctx context.Context, req PackRequest, w io.Writer) error {
	if g.nativePackBlocked() {
		return errPackFallback
	}
	rq := packwrite.Request{Thin: req.Thin, OfsDelta: req.OfsDelta, IncludeTag: req.IncludeTag}
	for _, id := range req.Wants {
		v, err := packfile.ParseID(id)
		if err != nil {
			return errPackFallback
		}
		rq.Want = append(rq.Want, v)
	}
	for _, id := range req.Common {
		v, err := packfile.ParseID(id)
		if err != nil {
			return errPackFallback
		}
		rq.Have = append(rq.Have, v)
	}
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
		if err := ctx.Err(); err != nil {
			return err
		}
		return errPackFallback
	}
	if req.IncludeTag {
		refs, err := g.Refs(ctx)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return errPackFallback
		}
		type pair struct{ tag, peeled packfile.ID }
		var tags []pair
		for _, r := range refs {
			if r.Peeled == "" || !strings.HasPrefix(r.Name, "refs/tags/") {
				continue
			}
			t, e1 := packfile.ParseID(r.ID)
			p, e2 := packfile.ParseID(r.Peeled)
			if e1 != nil || e2 != nil {
				return errPackFallback
			}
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
	plan, err := packwrite.NewPlan(ctx, s, rq)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("%w: %v", errPackFallback, err)
	}
	// From here on nothing falls back: the first byte may be written.
	_, err = plan.Write(ctx, w)
	return err
}
