package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// Native object questions: "what is the final, non-tag object behind this id"
// (gitrevisions(7): <rev>^{} peels tags recursively until a non-tag) and "is
// this id a commit" are answered from the object store in Go, with no
// `git cat-file` process.
//
// What git does, and what this copies:
//
//   - git-cat-file(1) --batch-check prints "<input> missing" for an object that is
//     not there, and the object's name or type otherwise. A missing object is an
//     answer here too, in the same line format, so a caller reads both sources
//     alike.
//   - peel_object (refs.c) and deref_tag (tag.c) follow a tag's "object" header
//     to the tagged object and repeat while it is a tag; parse_tag_buffer
//     (tag.c) takes the "object" and "type" headers, and refuses a buffer under
//     64 bytes or without a terminated "tag" header after them (a tag git cannot
//     parse fails the listing there): this parser reads the same three headers
//     and hands any other shape to git, which then fails as before.
//     deref_tag has no bound (a cycle needs a hash collision); this walk stops at
//     maxPeelDepth and hands the question to git.
//   - upload-pack.c got_oid counts an id as a common "have" when the object
//     exists and is a commit (a "have" of a tree or blob is ignored).
//
// The store is opened once and kept (nativeStore), under nativeLimits. It is
// not opened, and git answers, when:
// GitRepo.NoNativeObjects is set; the objects directory has alternates or
// anything else odb refuses (odb does not read alternates; an object format
// other than sha1 is refused before git as well, by checkConfig); the open took
// longer than GitTimeout (then for slowOpenTTL), or another call was still in
// it after that long; or a native answer would be an
// error (a tag over maxTagBytes, a corrupt object, a chain deeper than
// maxPeelDepth). Replace refs and lazy
// fetch are never consulted, as GIT_NO_REPLACE_OBJECTS=1 and
// GIT_NO_LAZY_FETCH=1 make git do for the process path.
const (
	// maxPeelDepth bounds a chain of tags. Real chains are one or two links.
	maxPeelDepth = 64
	// maxTagBytes bounds the tag object read for its two headers.
	maxTagBytes = 1 << 20
)

// errNativeRefused says a native answer is not trustworthy and git decides.
var errNativeRefused = errors.New("gitproto: native object read refused")

// objectStore is the part of *odb.Store the peel uses.
type objectStore interface {
	Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error)
	Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error)
}

// nativeLimits bound the one store a GitRepo keeps for its life: the pack
// indexes are held in memory (the sum of their sizes is what stays resident), so
// a repository whose indexes exceed this is refused natively and git answers, as
// it did before the native reads. The odb defaults (2 GiB) are meant for a
// short-lived store, not one a server keeps. So is its delta base cache (96
// MiB): what is read here is tags, which are small.
var nativeLimits = odb.Limits{
	DeltaCacheBytes:  16 << 20,
	MaxIdxBytes:      256 << 20,
	MaxIdxTotalBytes: 512 << 20,
	MaxObjectBytes:   16 << 20,
	MaxDeltaWork:     1 << 30,
}

// nativeStore is the object store a GitRepo shares between its calls (and so
// between the goroutines of a server): opened once, on first use, not once per
// call. odb.Store is safe for concurrent use, and it makes what it holds match
// objects/pack again when a lookup misses (git's reprepare_packed_git,
// packfile.c), so a pack a push adds later is seen without reopening. Git
// itself keeps its packed_git list for the life of a process and rescans on a
// miss the same way. odb does not read alternates: it refuses them when it opens,
// and again before it calls an object absent, so an alternate added after the
// store opened sends that call to git.
type nativeStore struct {
	// held guards the fields below. It is a mutex a caller can stop waiting for:
	// a channel of capacity 1, full while a call has it (lock, unlock).
	held    chan struct{}
	s       *odb.Store
	closed  bool
	refused *refusal // why not s: the open was refused, and objects/pack has not changed since
	// slowUntil is when an open may be tried again after GitTimeout stopped one;
	// git answers until then. The zero time is no slow open.
	slowUntil time.Time
}

const (
	// refusalSettle is odb's settleWindow: a directory whose mtime is not older
	// than this when it was read may change again without its mtime showing it.
	refusalSettle = 2 * time.Second
	// refusalTTL bounds how long a refusal is believed. The refusal can have
	// causes beside objects/pack (an alternates file, the config), so it is
	// retried now and then whatever the directory says; between two retries
	// every call goes straight to git.
	refusalTTL = time.Minute
	// slowOpenTTL is how long git answers after an open that GitTimeout stopped.
	// Trying again costs one call that whole timeout, and the calls that wait for
	// it up to as much, so it is rarer than the retry of a refusal; and it does not depend
	// on objects/pack, which a push changes without making the open any faster.
	slowOpenTTL = 10 * time.Minute
)

// now is the clock of the refusal cache; a variable so that a test can move it.
var now = time.Now

// refusal is a refused open of the native store, remembered so that the next
// calls do not load every pack index again only to be refused again (the open
// reads and validates every idx, up to nativeLimits' 512 MiB, before it can
// refuse): the cost fell on every call, with the store held, for any client
// that can send a request. git, which answers instead, never reads an idx it
// is not asked about.
type refusal struct {
	pack fs.FileInfo // objects/pack as it was read BEFORE the open
	at   time.Time   // when it was read
}

// holds reports whether the refusal still stands at time t for objects/pack
// as cur shows it: the same directory (a pack added or removed changes its
// mtime), read at t no later than refusalTTL after the refusal, and, when the
// directory was too recent to be trusted at the time (its mtime within
// refusalSettle of that reading), only until refusalSettle has passed, so that
// a change that left no new mtime is not hidden for longer than that.
func (r *refusal) holds(cur fs.FileInfo, t time.Time) bool {
	if r == nil || cur == nil || !os.SameFile(r.pack, cur) || r.pack.Size() != cur.Size() || !r.pack.ModTime().Equal(cur.ModTime()) {
		return false
	}
	age := t.Sub(r.at)
	if age >= refusalTTL {
		return false
	}
	return r.at.Sub(r.pack.ModTime()) > refusalSettle || age < refusalSettle
}

// nativeInit guards the lazy creation of GitRepo.native, so that a GitRepo
// built as a struct literal needs no constructor.
var nativeInit sync.Mutex

func (g *GitRepo) nativeStore() *nativeStore {
	nativeInit.Lock()
	defer nativeInit.Unlock()
	if g.native == nil {
		g.native = &nativeStore{held: make(chan struct{}, 1)}
	}
	return g.native
}

// lock takes the store for one call. A store nobody has is taken whatever ctx
// says; otherwise the wait, which can be as long as the open another call is
// in, ends with ctx or after GitTimeout, and lock is then false.
func (n *nativeStore) lock(ctx context.Context, g *GitRepo) bool {
	select {
	case n.held <- struct{}{}:
		return true
	default:
	}
	wctx, cancel := g.bound(ctx)
	defer cancel()
	select {
	case n.held <- struct{}{}:
		return true
	case <-wctx.Done():
		return false
	}
}

func (n *nativeStore) unlock() { <-n.held }

func (n *nativeStore) close() error {
	n.held <- struct{}{}
	defer n.unlock()
	n.closed = true
	if n.s == nil {
		return nil
	}
	err := n.s.Close()
	n.s = nil
	return err
}

// storeHolder hands the shared store to one call, on first use.
type storeHolder struct {
	g     *GitRepo
	r     *repo.Repository // the repository to read the objects of, or nil
	s     *odb.Store
	tried bool
}

// openStore opens the objects directory; a variable so that a test can make it
// return a store together with an error.
var openStore = odb.OpenContext

// packInfo is the stat of objects/pack, through the repository's handle when
// the holder has one.
func (h *storeHolder) packInfo() (fs.FileInfo, error) {
	if h.r != nil {
		return h.r.PackInfo()
	}
	dir, err := h.g.objectsDir()
	if err != nil {
		return nil, err
	}
	return os.Stat(filepath.Join(dir, "pack"))
}

// get returns the shared store, opening it on first use under ctx and
// GitTimeout; nil when the native read cannot answer (git then does), an open
// that GitTimeout stopped among them, or when ctx ended first (the caller reads
// ctx.Err). A wait for the open of another call is under ctx and a GitTimeout
// of its own, so get takes at most two.
func (h *storeHolder) get(ctx context.Context) *odb.Store {
	if h.tried {
		return h.s
	}
	h.tried = true
	if h.g.NoNativeObjects {
		return nil
	}
	// The refusal that precedes every git process (a config naming a promisor
	// remote, a partial clone, a remote helper or an include) holds for the
	// native read as well: git then decides, and refuses.
	if h.g.checkConfig() != nil {
		return nil
	}
	n := h.g.nativeStore()
	if !n.lock(ctx, h.g) {
		return nil // another call has it, in an open: git decides, if ctx has not ended
	}
	defer n.unlock()
	if n.closed {
		return nil
	}
	if n.s != nil {
		h.s = n.s
		return h.s
	}
	if now().Before(n.slowUntil) {
		return nil // the last open outlived GitTimeout: git decides, no idx is read
	}
	// objects/pack is read before the open: a pack installed in between shows as
	// a later mtime at the next call, never as a missed one.
	pi, perr := h.packInfo()
	if perr == nil && n.refused.holds(pi, now()) {
		return nil // refused before, nothing has changed: git decides, no idx is read
	}
	n.refused = nil
	seen := now()
	// The open has a bound of its own: it loads every pack index, which can take
	// as long as a read of a large repository.
	octx, cancel := h.g.bound(ctx)
	defer cancel()
	var err error
	switch {
	case h.r != nil:
		h.s, err = h.r.ObjectsContext(octx, nativeLimits)
	default:
		var dir string
		if dir, err = h.g.objectsDir(); err == nil {
			h.s, err = openStore(octx, dir, nativeLimits)
		}
	}
	if err != nil && ctx.Err() == nil && octx.Err() != nil {
		// GitTimeout stopped the open, not the caller: the store is slow, which is
		// no refusal. git answers, and the open is not tried again for a while.
		h.s = nil
		n.slowUntil = now().Add(slowOpenTTL)
		return nil
	}
	if err != nil {
		h.s = nil // not one the native reader vouches for: git decides
		// A refusal is remembered; an open that ctx stopped is no refusal.
		if perr == nil && ctx.Err() == nil {
			n.refused = &refusal{pack: pi, at: seen}
		}
		return nil
	}
	n.s = h.s
	return h.s
}

// nativeRun runs f on the shared object store under GitTimeout. done is false
// when the store cannot answer (f returned false, or there is no store, or its
// open, by this call or another, outlived GitTimeout) and git must; err is the
// caller's cancellation or the deadline of the native read, in which case git is
// not asked either.
func (g *GitRepo) nativeRun(ctx context.Context, h *storeHolder, f func(context.Context, objectStore) bool) (done bool, err error) {
	s := h.get(ctx)
	// The read starts its own GitTimeout: the open (get) had one, and what it
	// used is not taken from the read.
	nctx, cancel := g.bound(ctx)
	defer cancel()
	if s == nil {
		return false, nctx.Err()
	}
	if f(nctx, s) {
		return true, nil
	}
	// nctx is a child of ctx: its error is the caller's cancellation or deadline
	// when that came first, else the native deadline, else nil (git decides).
	return false, nctx.Err()
}

// peelBatch answers `cat-file --batch-check=%(objectname)` for "<id>^{}" of
// every id: one line each, the fully peeled id, or "<id>^{} missing". Native
// when the store allows it, else one git process.
func (g *GitRepo) peelBatch(ctx context.Context, h *storeHolder, ids []string) ([]string, error) {
	var lines []string
	done, err := g.nativeRun(ctx, h, func(c context.Context, s objectStore) bool {
		var perr error
		lines, perr = peelStore(c, s, ids)
		return perr == nil
	})
	if err != nil {
		return nil, err
	}
	if done {
		return lines, nil
	}
	// refused or failed natively: git answers below
	var in strings.Builder
	for _, id := range ids {
		in.WriteString(id + "^{}\n")
	}
	return g.catFileLines(ctx, in.String(), len(ids))
}

// peelStore is peelAll; a variable so that a test can make the native read block
// on its context.
var peelStore = peelAll

func peelAll(ctx context.Context, s objectStore, ids []string) ([]string, error) {
	lines := make([]string, len(ids))
	for i, id := range ids {
		p, found, err := peelTag(ctx, s, id)
		if err != nil {
			return nil, err
		}
		if found {
			lines[i] = p
		} else {
			lines[i] = id + "^{} missing"
		}
	}
	return lines, nil
}

// peelTag returns the first non-tag object reached from id through tag
// "object" headers; found is false when id, or a tag's target, is absent.
func peelTag(ctx context.Context, s objectStore, id string) (peeled string, found bool, err error) {
	cur, err := packfile.ParseID(id)
	if err != nil {
		return "", false, err
	}
	var want packfile.Type // the type the previous tag declared, 0 for the first object
	for depth := 0; ; depth++ {
		t, ok, err := s.Type(ctx, cur)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, nil
		}
		if want != 0 && t != want {
			// git refuses a tag whose "type" header lies about its target.
			return "", false, fmt.Errorf("%w: tag declares type %s for %s, which is a %s", errNativeRefused, want, cur, t)
		}
		if t != packfile.Tag {
			// git parses the object it lists (for-each-ref: parse_object_buffer), so
			// a truncated loose object fails Refs there. Type reads only the loose
			// header: read the object (bounded, verified) so that an unreadable one
			// is refused here and git fails as it does. A large blob or tree is
			// refused by the bound too, and git answers.
			if _, _, err := s.Read(ctx, cur, maxTagBytes); err != nil {
				return "", false, err
			}
			return cur.String(), true, nil
		}
		if depth >= maxPeelDepth {
			return "", false, fmt.Errorf("%w: more than %d chained tags", errNativeRefused, maxPeelDepth)
		}
		_, data, err := s.Read(ctx, cur, maxTagBytes)
		if err != nil {
			return "", false, err
		}
		if cur, want, err = tagTarget(data); err != nil {
			return "", false, err
		}
	}
}

// minTagBytes is the least a tag git parses holds: "object " + 40 hex + "\n" +
// "type " + a name + "\n" + "tag " + a name + "\n" is at least 64 bytes
// (parse_tag_buffer refuses a buffer under hexsz + 24).
const minTagBytes = 64

// tagTarget reads the "object <40 hex>\ntype <name>\ntag <name>\n" headers that
// open a tag object (gitformat-pack(5) object types; git's parse_tag_buffer).
// A tag git would refuse is refused here, so that git answers and fails: one
// under minTagBytes, or without a newline-terminated "tag " header after "type".
func tagTarget(data []byte) (packfile.ID, packfile.Type, error) {
	var zero packfile.ID
	if len(data) < minTagBytes {
		return zero, 0, fmt.Errorf("%w: tag of %d bytes", errNativeRefused, len(data))
	}
	rest, ok := bytes.CutPrefix(data, []byte("object "))
	if !ok || len(rest) < 41 || rest[40] != '\n' {
		return zero, 0, fmt.Errorf("%w: tag without an object header", errNativeRefused)
	}
	id, err := packfile.ParseID(string(rest[:40]))
	if err != nil {
		return zero, 0, fmt.Errorf("%w: tag with a bad object id", errNativeRefused)
	}
	rest, ok = bytes.CutPrefix(rest[41:], []byte("type "))
	if !ok {
		return zero, 0, fmt.Errorf("%w: tag without a type header", errNativeRefused)
	}
	// An unterminated type line leaves no "tag " header after it: refused below.
	name, rest, _ := bytes.Cut(rest, []byte("\n"))
	var typ packfile.Type
	switch string(name) {
	case "commit":
		typ = packfile.Commit
	case "tree":
		typ = packfile.Tree
	case "blob":
		typ = packfile.Blob
	case "tag":
		typ = packfile.Tag
	default:
		return zero, 0, fmt.Errorf("%w: tag with an unknown type", errNativeRefused)
	}
	rest, ok = bytes.CutPrefix(rest, []byte("tag "))
	if !ok {
		return zero, 0, fmt.Errorf("%w: tag without a tag header", errNativeRefused)
	}
	if !bytes.Contains(rest, []byte("\n")) {
		return zero, 0, fmt.Errorf("%w: tag with an unterminated tag header", errNativeRefused)
	}
	return id, typ, nil
}

// commitsNative returns, in input order, the ids that exist and are commits.
// ok is false when the store cannot answer and git must.
func commitsNative(ctx context.Context, s objectStore, ids []string) (common []string, ok bool) {
	for _, id := range ids {
		pid, err := packfile.ParseID(id)
		if err != nil {
			return nil, false
		}
		t, found, err := s.Type(ctx, pid)
		if err != nil {
			return nil, false
		}
		if found && t == packfile.Commit {
			common = append(common, id)
		}
	}
	return common, true
}
