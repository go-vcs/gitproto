package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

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
//     (tag.c) reads only the "object" and "type" headers, so does this parser.
//     deref_tag has no bound (a cycle needs a hash collision); this walk stops at
//     maxPeelDepth and hands the question to git.
//   - upload-pack.c got_oid counts an id as a common "have" when the object
//     exists and is a commit (a "have" of a tree or blob is ignored).
//
// The store is opened for the call. It is not opened, and git answers, when:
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

// storeHolder opens the object store at most once per call, on first use.
type storeHolder struct {
	g     *GitRepo
	r     *repo.Repository // the repository to read the objects of, or nil
	s     *odb.Store
	tried bool
}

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
	var err error
	switch {
	case h.r != nil:
		h.s, err = h.r.Objects(odb.Limits{})
	default:
		var dir string
		if dir, err = h.g.objectsDir(); err == nil {
			h.s, err = odb.Open(dir, odb.Limits{})
		}
	}
	if err != nil {
		h.s = nil // not one the native reader vouches for: git decides
	}
	return h.s
}

func (h *storeHolder) close() {
	if h.s != nil {
		h.s.Close()
		h.s = nil
	}
}

// peelBatch answers `cat-file --batch-check=%(objectname)` for "<id>^{}" of
// every id: one line each, the fully peeled id, or "<id>^{} missing". Native
// when the store allows it, else one git process.
func (g *GitRepo) peelBatch(ctx context.Context, h *storeHolder, ids []string) ([]string, error) {
	if s := h.get(); s != nil {
		lines, err := peelAll(ctx, s, ids)
		switch {
		case err == nil:
			return lines, nil
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		// refused or failed natively: git answers below
	}
	var in strings.Builder
	for _, id := range ids {
		in.WriteString(id + "^{}\n")
	}
	return g.catFileLines(ctx, in.String(), len(ids))
}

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

// tagTarget reads the "object <40 hex>\ntype <name>\n" headers that open a tag
// object (gitformat-pack(5) object types; git's parse_tag_buffer).
func tagTarget(data []byte) (packfile.ID, packfile.Type, error) {
	var zero packfile.ID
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
	name, _, ok := bytes.Cut(rest, []byte("\n"))
	if !ok {
		return zero, 0, fmt.Errorf("%w: tag with an unterminated type header", errNativeRefused)
	}
	switch string(name) {
	case "commit":
		return id, packfile.Commit, nil
	case "tree":
		return id, packfile.Tree, nil
	case "blob":
		return id, packfile.Blob, nil
	case "tag":
		return id, packfile.Tag, nil
	}
	return zero, 0, fmt.Errorf("%w: tag with an unknown type", errNativeRefused)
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
