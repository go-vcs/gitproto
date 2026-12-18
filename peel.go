package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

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
// GitRepo.NoNativeObjects is set; the objects directory has alternates, a
// non-SHA-1 format or anything else odb refuses (odb does not read
// alternates); or a native answer would be an error (a tag over maxTagBytes, a
// corrupt object, a chain deeper than maxPeelDepth). Replace refs and lazy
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
// short-lived store, not one a server keeps.
var nativeLimits = odb.Limits{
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
// miss the same way. An alternates file added to a repository after the store
// opened is not seen (odb refuses alternates when it opens).
type nativeStore struct {
	mu     sync.Mutex
	s      *odb.Store
	closed bool
}

// nativeInit guards the lazy creation of GitRepo.native, so that a GitRepo
// built as a struct literal needs no constructor.
var nativeInit sync.Mutex

func (g *GitRepo) nativeStore() *nativeStore {
	nativeInit.Lock()
	defer nativeInit.Unlock()
	if g.native == nil {
		g.native = &nativeStore{}
	}
	return g.native
}

func (n *nativeStore) close() error {
	n.mu.Lock()
	defer n.mu.Unlock()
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
var openStore = odb.Open

func (h *storeHolder) get() *odb.Store {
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
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return nil
	}
	if n.s != nil {
		h.s = n.s
		return h.s
	}
	var err error
	switch {
	case h.r != nil:
		h.s, err = h.r.Objects(nativeLimits)
	default:
		var dir string
		if dir, err = h.g.objectsDir(); err == nil {
			h.s, err = openStore(dir, nativeLimits)
		}
	}
	if err != nil {
		h.s = nil // not one the native reader vouches for: git decides
		return nil
	}
	n.s = h.s
	return h.s
}

// nativeRun runs f on the shared object store under GitTimeout. done is false
// when the store cannot answer (f returned false, or there is no store) and git
// must; err is the caller's cancellation or the deadline of the native read, in
// which case git is not asked either.
func (g *GitRepo) nativeRun(ctx context.Context, h *storeHolder, f func(context.Context, objectStore) bool) (done bool, err error) {
	s := h.get()
	if s == nil {
		return false, nil
	}
	nctx, cancel := g.bound(ctx)
	defer cancel()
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
