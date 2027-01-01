package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// Reading refs without a process.
//
// A fetch must know the advertised tips before it generates a pack, and a
// `git for-each-ref` process for that costs about as much as everything else
// in the request. This file reads the "files" ref backend directly:
//
//   - gitrepository-layout(5): refs/ holds one file per ref, packed-refs
//     "records the same information ... in a more efficient way", and HEAD is
//     "a symref ... to the refs/heads/ namespace", or a detached object id.
//   - packed-refs, as git's refs/packed-backend.c reads it: an optional
//     header "# pack-refs with: " followed by space separated traits;
//     "fully-peeled" means every peelable ref has a "^<oid>" line right after
//     it and a ref without one is not peelable; records are
//     "<40 hex> <refname>\n"; the file is sorted when "sorted" is a trait.
//   - A loose ref overrides the packed one of the same name.
//   - Which backend a repository uses is its config: extensions.refStorage
//     ("files" or "reftable"; the key is absent for files). A reftable
//     repository keeps its refs in reftable/ and a stub HEAD, so reading
//     refs/ and packed-refs there would answer "no refs" without an error.
//
// Anything this reader does not fully understand is not guessed at: it
// returns errUnsupported and Refs asks git, which is the oracle. Anything
// over a bound is refused with errRefBound.
var errUnsupported = errors.New("gitproto: ref layout not read natively")

// errRefBound is returned when a ref store exceeds a bound; the request is
// refused, not delegated (git would read the whole of it).
type errRefBound struct{ what string }

func (e *errRefBound) Error() string { return "gitproto: ref store too large: " + e.what }

// The bounds are variables only so that tests can lower them.
var (
	maxPackedRefsBytes = 256 << 20 // size of packed-refs
	maxRefLineBytes    = 8 << 10   // one packed-refs line, or one loose ref file
	maxConfigBytes     = 1 << 20   // size of the config read for extensions.refStorage
	maxRefCount        = 1 << 20   // refs, loose and packed together
	maxRefDirDepth     = 64        // directory levels under refs/
	maxSymrefDepth     = 5         // git's own bound on symbolic ref chains
)

// refRead maps an error of a *repo.Repository read to this file's policy: a
// missing file stays missing (the caller decides), a file over its bound is
// refused (errRefBound), a file that is not regular where a regular one was
// listed (a FIFO or device swapped in after the listing) is a hard error, never
// handed to git, which would block on it, and anything else is not read
// natively.
func refRead(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return err
	case errors.Is(err, packfile.ErrLimit):
		return &errRefBound{what + " larger than the bound"}
	case errors.Is(err, repo.ErrNotRepository):
		// Only a refusal with no underlying error is the non-regular file; a
		// permission or I/O error keeps its errno (errors.Is(err, fs.ErrPermission)).
		var re *repo.Error
		if errors.As(err, &re) && re.Err != nil {
			return fmt.Errorf("gitproto: %s could not be read: %w", what, err)
		}
		return fmt.Errorf("gitproto: %s is not a regular file: %w", what, err)
	}
	return errUnsupported
}

// rawRef is one ref as stored.
type rawRef struct {
	id     string // object id, "" for a symbolic ref until resolved
	target string // direct target of a symbolic ref
	peeled string // fully peeled id, when the store records one
	loose  bool
}

// refsNative lists the refs of a "files" repository without a process, or
// returns errUnsupported when the repository is not one this reader handles.
func (g *GitRepo) refsNative(ctx context.Context, wantPeel bool) ([]Ref, error) {
	r := g.Repo
	if r == nil {
		// No opened repository: open one for this call. A directory that
		// does not open is not one this reader vouches for; git decides.
		// (An empty Dir is one: repo.Open refuses it as ErrNotRepository.)
		var err error
		if r, err = repo.Open(g.Dir, repo.Options{}); err != nil {
			if ConfigBeyondReader(err) {
				return nil, errUnsupported // git serves it, bounded by GitTimeout
			}
			if errors.Is(err, packfile.ErrLimit) { // an oversized HEAD: refused, not handed to git
				return nil, &errRefBound{"HEAD larger than the bound"}
			}
			return nil, errUnsupported
		}
		defer r.Close()
	}
	return g.refsOf(ctx, r, wantPeel)
}

func (g *GitRepo) refsOf(ctx context.Context, r *repo.Repository, wantPeel bool) ([]Ref, error) {
	if err := checkFilesBackend(r); err != nil {
		return nil, err
	}
	head, err := r.ReadFile("HEAD", int64(maxRefLineBytes))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errUnsupported // no HEAD: not a repository this reader knows
		}
		return nil, refRead(err, "HEAD")
	}
	// Anything but "ref: refs/..." (a detached HEAD, garbage) is git's to judge.
	headTarget, headID, _ := parseRefContent(head)
	if headTarget == "" || headID != "" {
		return nil, errUnsupported
	}

	all := map[string]*rawRef{}
	// Loose refs first, packed second: pack-refs writes the packed file
	// before it deletes the loose ones, so this order never misses a ref
	// that is being packed.
	if err := walkLoose(ctx, r, "refs", 0, all); err != nil { // one budget for the whole walk
		return nil, err
	}
	packed, err := readPacked(r)
	if err != nil {
		return nil, err
	}
	for name, p := range packed {
		if _, ok := all[name]; !ok {
			if len(all) >= maxRefCount {
				return nil, &errRefBound{"more than a million refs"}
			}
			all[name] = p
		}
	}

	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	slices.Sort(names) // bytewise, as for-each-ref's refname order

	// resolve follows symbolic refs to the ref that holds an id.
	resolve := func(name string) (rawRef, string, error) {
		r := all[name]
		for depth := 0; r != nil && r.target != ""; depth++ {
			if depth >= maxSymrefDepth {
				return rawRef{}, "", errUnsupported
			}
			name = r.target
			r = all[name]
		}
		var fin rawRef
		if r != nil {
			fin = *r
		}
		if r == nil {
			return fin, "", errUnsupported // a dangling symbolic ref: git decides
		}
		return fin, name, nil
	}

	refs := make([]Ref, 0, len(names)+1)
	var peel []int // refs[i] needs its tag chain peeled
	for _, n := range names {
		fin, finName, err := resolve(n)
		if err != nil {
			return nil, err
		}
		ref := Ref{Name: n, ID: fin.id, Peeled: fin.peeled}
		if all[n].target != "" {
			ref.Target = finName // git reports the end of a symref chain
		}
		// A loose ref outside refs/heads/ may name a tag object, and a loose
		// file does not say. (git refuses to write a non-commit under
		// refs/heads/, so those are commits.)
		if fin.loose && !strings.HasPrefix(finName, "refs/heads/") {
			peel = append(peel, len(refs))
		}
		refs = append(refs, ref)
	}
	if wantPeel && len(peel) > 0 {
		ids := make([]string, len(peel))
		for k, i := range peel {
			ids[k] = refs[i].ID
		}
		store := &storeHolder{g: g, r: r}
		lines, err := g.peelBatch(ctx, store, ids)
		if err != nil {
			return nil, err
		}
		for k, i := range peel {
			ans := ""
			if k < len(lines) {
				ans = lines[k]
			}
			if !ValidOID(ans) {
				return nil, errUnsupported // missing or odd: git decides
			}
			if ans != refs[i].ID {
				refs[i].Peeled = ans
			}
		}
	}

	h := Ref{Name: "HEAD", Target: headTarget}
	if i, ok := slices.BinarySearch(names, headTarget); ok {
		// HEAD names a listed ref: its id and peel are that ref's.
		h.ID, h.Peeled = refs[i].ID, refs[i].Peeled
	}
	// Otherwise HEAD is unborn: no id, as for a symbolic-ref to nothing.
	return slices.Insert(refs, 0, h), nil
}

// checkFilesBackend refuses (errUnsupported) a repository that is not a plain
// "files" one: a reftable or unknown extensions.refStorage, a reftable
// directory, an include in the config. A linked worktree is read: its HEAD and
// per-worktree refs from its own git directory, the rest from the common one
// (the Repository routes each name, as git rev-parse --git-path does).
func checkFilesBackend(r *repo.Repository) error {
	return checkFilesBackendCharged(r, nil)
}

// budgetRefusal is an error of the shared byte budget, as opposed to a verdict
// about the repository: a caller that wraps the other kind must pass this one
// through as it is.
type budgetRefusal struct{ err error }

func (e budgetRefusal) Error() string { return e.err.Error() }
func (e budgetRefusal) Unwrap() error { return e.err }

// checkFilesBackendCharged is checkFilesBackend with the bytes of the config
// read charged through charge (nil: not charged). A charge that refuses comes
// back as a budgetRefusal.
func checkFilesBackendCharged(r *repo.Repository, charge func(what string, n int64) error) error {
	if _, err := r.Lstat("reftable"); !errors.Is(err, fs.ErrNotExist) {
		return errUnsupported // present, or unreadable: not "plain files"
	}
	cfg, err := r.ReadFile("config", int64(maxConfigBytes))
	if errors.Is(err, repo.ErrNotRepository) {
		return refRead(err, "config") // a FIFO or device: git would block on it
	}
	if err == nil && charge != nil {
		if cerr := charge("the config", int64(len(cfg))); cerr != nil {
			return budgetRefusal{cerr}
		}
	}
	if err != nil || !configIsFilesBackend(cfg) {
		return errUnsupported
	}
	return nil
}

// configIsFilesBackend reports whether the config says the files backend:
// no extensions.refStorage at all, or exactly "files". Any mention of
// refStorage that is not parsed as exactly that, and any include, is "no".
func configIsFilesBackend(cfg []byte) bool {
	low := bytes.ToLower(cfg)
	if bytes.Contains(low, []byte("[include")) {
		return false
	}
	if !bytes.Contains(low, []byte("refstorage")) {
		return true
	}
	section := ""
	found := ""
	n := 0
	for line := range bytes.SplitSeq(low, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		switch {
		case strings.HasPrefix(s, "["):
			// An unclosed "[name" gets section "", which counts no refStorage
			// key and so answers no below.
			end := strings.IndexAny(s, "] \t\"")
			section = s[1:max(end, 1)]
		case section == "extensions" && strings.HasPrefix(s, "refstorage"):
			k, v, ok := strings.Cut(s, "=")
			_ = ok // no "=": k is the whole line, found stays empty, the answer is no
			if strings.TrimSpace(k) != "refstorage" {
				return false
			}
			found = strings.Trim(strings.TrimSpace(v), `"`)
			n++
		}
	}
	return n == 1 && found == "files" && bytes.Count(low, []byte("refstorage")) == 1
}

// parseRefContent parses a loose ref or HEAD file: "ref: <name>" gives a
// target, a 40 hex digit id gives an id.
func parseRefContent(b []byte) (target, id string, err error) {
	s := strings.TrimSuffix(string(b), "\n")
	if rest, ok := strings.CutPrefix(s, "ref: "); ok {
		rest = strings.TrimSpace(rest)
		if !validRefName(rest) || !strings.HasPrefix(rest, "refs/") {
			return "", "", errUnsupported
		}
		return rest, "", nil
	}
	if ValidOID(s) {
		return "", s, nil
	}
	return "", "", errUnsupported
}

// validRefName is a conservative subset of git check-ref-format: a name it
// rejects is handed to git, never accepted.
func validRefName(n string) bool {
	if n == "" || n == "@" || strings.HasSuffix(n, "/") || strings.HasSuffix(n, ".") ||
		strings.Contains(n, "..") || strings.Contains(n, "@{") || strings.Contains(n, "//") {
		return false
	}
	// Each "/"-separated component; walked in place, no Split allocation.
	for rest, more := n, true; more; {
		var c string
		c, rest, more = strings.Cut(rest, "/")
		if c == "" || c[0] == '.' || strings.HasSuffix(c, ".lock") {
			return false
		}
	}
	for i := 0; i < len(n); i++ {
		switch c := n[i]; {
		case c < 0x20 || c == 0x7f:
			return false
		case strings.IndexByte(" ~^:?*[\\", c) >= 0:
			return false
		}
	}
	return true
}

// perWorktreeDirs are the directories under refs/ that a linked worktree keeps
// in its own git directory; git adds them to the listing of refs/ by hand
// because the common directory's refs/ does not hold them
// (add_per_worktree_entries_to_dir, refs/files-backend.c).
var perWorktreeDirs = []string{"bisect", "worktree", "rewritten"}

// walkHook, when set (tests only), runs after a directory is listed and before
// its entries are read: the window in which a ref can be packed away.
var walkHook func(dir string)

// walkLoose reads the loose refs under the directory name (a slash name such as
// "refs/heads") into all, through the Repository's handles: every directory and
// file is opened on them, so each name is read where Path says it lives.
func walkLoose(ctx context.Context, r *repo.Repository, name string, depth int, all map[string]*rawRef) error {
	budget := maxRefCount
	return walkLooseBudget(ctx, r, name, depth, all, &budget)
}

// walkLooseBudget is walkLoose with one budget shared by the whole walk: every
// directory, lock file and non-regular entry spends one unit (refs are bounded
// by len(all)), so the entries held across all directories, not only per
// directory, stay within maxRefCount and a tree of many small or empty
// directories is refused.
func walkLooseBudget(ctx context.Context, r *repo.Repository, name string, depth int, all map[string]*rawRef, budget *int) error {
	if depth > maxRefDirDepth {
		return &errRefBound{"refs/ nested deeper than the bound"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ents, err := r.ReadDir(name, maxRefCount)
	if err != nil {
		if depth > 0 && errors.Is(err, fs.ErrNotExist) {
			return nil // packed away while we walked
		}
		if errors.Is(err, packfile.ErrLimit) {
			return &errRefBound{name + " lists more entries than the bound"}
		}
		return errUnsupported
	}
	for _, e := range ents {
		// Everything that does not become a ref is charged: directories, lock
		// files, and every non-regular entry (FIFO, socket, device, symlink) the
		// switch below skips. Regular files are counted by len(all).
		if !e.Type().IsRegular() || strings.HasSuffix(e.Name(), ".lock") {
			if *budget--; *budget < 0 {
				return &errRefBound{"refs/ holds more entries than the bound"}
			}
		}
	}
	names := make([]string, 0, len(ents)+len(perWorktreeDirs))
	kinds := make(map[string]fs.FileMode, len(ents)+len(perWorktreeDirs))
	for _, e := range ents {
		names = append(names, e.Name())
		kinds[e.Name()] = e.Type()
	}
	if walkHook != nil {
		walkHook(name)
	}
	var wtDirs []string // the worktree's own directories shadowed by a shared non-directory
	if name == "refs" && r.Linked {
		for _, d := range perWorktreeDirs {
			// A directory of that name is the worktree's own. A non-directory
			// of that name in the common directory (a shared ref; "refs/worktree/"
			// is per-worktree, slash included) stays as listed AND does not hide
			// the worktree's directory: git lists both (the dir entry is distinct
			// from the file entry). The non-directory is never opened here when it
			// is not a regular file, and the directory is read per worktree.
			k, ok := kinds[d]
			if ok && !k.IsDir() {
				wtDirs = append(wtDirs, d)
				continue
			}
			if !ok {
				names = append(names, d)
			}
			kinds[d] = fs.ModeDir
		}
	}
	for _, d := range wtDirs {
		if err := walkLooseBudget(ctx, r, name+"/"+d, depth+1, all, budget); err != nil {
			return err
		}
	}
	for _, base := range names {
		sub := name + "/" + base
		kind := kinds[base]
		switch {
		case kind.IsDir():
			if err := walkLooseBudget(ctx, r, sub, depth+1, all, budget); err != nil {
				return err
			}
		case strings.HasSuffix(base, ".lock"):
			continue // git's own lock files are not refs
		case kind.IsRegular():
			if !validRefName(sub) {
				return errUnsupported
			}
			b, err := r.ReadFile(sub, int64(maxRefLineBytes))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue // packed away between the listing and the read
				}
				return refRead(err, sub)
			}
			target, id, err := parseRefContent(b)
			if err != nil {
				return err
			}
			if len(all) >= maxRefCount {
				return &errRefBound{"more than a million refs"}
			}
			all[sub] = &rawRef{id: id, target: target, loose: true}
		case kind&fs.ModeSymlink != 0:
			return errUnsupported // git follows and judges it
		default:
			// A FIFO, device or socket is no ref: git's loose_fill_ref_dir
			// takes only regular files, directories and symlinks, so it is
			// skipped, never opened.
			continue
		}
	}
	return nil
}

// readPacked reads packed-refs from the common directory; a missing file is no
// packed refs.
func readPacked(r *repo.Repository) (map[string]*rawRef, error) {
	b, err := r.ReadFile("packed-refs", int64(maxPackedRefsBytes))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, refRead(err, "packed-refs")
	}
	return parsePackedRefs(b)
}

// parsePackedRefs parses the contents of a packed-refs file. A file git would
// call malformed, unsorted-by-claim or not fully peeled is errUnsupported.
func parsePackedRefs(b []byte) (map[string]*rawRef, error) {
	// One string for the whole file: every id and name below is a substring
	// of it, instead of one allocation per line. The refs keep it alive, and
	// the file is bounded (maxPackedRefsBytes).
	s := string(b)
	// A ref line is about 60 bytes; sizing the map and the records up front
	// avoids growth and one allocation per ref.
	est := min(strings.Count(s, "\n"), maxRefCount)
	out := make(map[string]*rawRef, est)
	recs := make([]rawRef, 0, est)
	fully := false
	if len(s) > 0 && s[0] == '#' {
		hdr, rest, found := strings.Cut(s, "\n")
		if !found || len(hdr) > maxRefLineBytes {
			return nil, errUnsupported
		}
		traits, ok := strings.CutPrefix(hdr, "# pack-refs with: ")
		if !ok {
			return nil, errUnsupported
		}
		for t := range strings.SplitSeq(traits, " ") {
			if t == "fully-peeled" {
				fully = true
			}
		}
		s = rest
	}
	// last starts as a record that already has a peel line, so a "^" line
	// before any ref is refused by the same test as a second one.
	last := &rawRef{peeled: "-"}
	for len(s) > 0 {
		line, rest, found := strings.Cut(s, "\n")
		if !found {
			return nil, errUnsupported // an unterminated last line
		}
		if len(line) > maxRefLineBytes {
			return nil, &errRefBound{"a packed-refs line longer than the bound"}
		}
		s = rest
		if rest, ok := strings.CutPrefix(line, "^"); ok {
			if last.peeled != "" || !ValidOID(rest) {
				return nil, errUnsupported
			}
			last.peeled = rest
			continue
		}
		id, name, ok := strings.Cut(line, " ")
		if !ok || !ValidOID(id) || !validRefName(name) || !strings.HasPrefix(name, "refs/") {
			return nil, errUnsupported
		}
		if _, dup := out[name]; dup {
			return nil, errUnsupported
		}
		if len(out) >= maxRefCount {
			return nil, &errRefBound{"more than a million refs"}
		}
		recs = append(recs, rawRef{id: id}) // cap est >= refs: never reallocates
		last = &recs[len(recs)-1]
		out[name] = last
	}
	if !fully && len(out) > 0 {
		return nil, errUnsupported // peeled-ness of a ref is unknown
	}
	return out, nil
}

// catFileLines runs one cat-file --batch-check over in (n lines) and returns
// the n answers.
func (g *GitRepo) catFileLines(ctx context.Context, in string, n int) ([]string, error) {
	out, err := g.run(ctx, in, "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != n {
		return nil, fmt.Errorf("gitproto: cat-file answered %d lines for %d refs", len(lines), n)
	}
	return lines, nil
}
