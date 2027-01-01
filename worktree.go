// SPDX-License-Identifier: BSD-3-Clause

package gitproto

// A work tree cleanliness check that never runs git: is the work tree
// identical to HEAD? The answer is computed from three things this module
// already reads natively, each bounded:
//
//   - HEAD: the ref files (HEAD, the loose ref, packed-refs), then the commit and
//     its trees from the object store (odb, which hashes every object it returns
//     and refuses alternates), never a replace ref, a commit-graph, a promisor
//     remote or a filter;
//   - the index (package index, git's gitformat-index): compared with the HEAD
//     tree, so a staged-but-uncommitted change is dirty, and with the disk;
//   - the disk: every tracked file is hashed as git hashes a blob ("blob <size>\0"
//     and the content; a symlink hashes its target). Nothing the index caches (the
//     stat data, the cache-tree, the untracked cache, fsmonitor) is trusted.
//
// Configuration cannot make this run code or answer for it: there is no process,
// no clean filter, no textconv, no .gitattributes, no .gitignore (an untracked
// file is untracked whatever the ignore files say) and no core.fileMode: the
// executable bit is compared as it is.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/go-vcs/gitproto/index"
	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/internal/winpath"
	"github.com/go-vcs/gitproto/objects"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// ErrUnbornHead is returned when HEAD names a branch that has no commit yet.
var ErrUnbornHead = errors.New("gitproto: worktree: HEAD is an unborn branch")

// DiffKind says how one path differs from HEAD.
type DiffKind string

// The kinds of difference CheckWorktree reports.
const (
	// DiffStaged: the index differs from the HEAD tree (added, removed,
	// changed content or mode, or an intent-to-add entry).
	DiffStaged DiffKind = "staged"
	// DiffModified: the file on disk differs from the index (content or the
	// executable bit).
	DiffModified DiffKind = "modified"
	// DiffMissing: a tracked path is not on disk.
	DiffMissing DiffKind = "missing"
	// DiffType: the disk has another kind of thing than the index (a directory
	// for a file, a symlink for a file, a FIFO), or a parent of the path is not
	// a real directory (a symlink).
	DiffType DiffKind = "type"
	// DiffUntracked: a file that is not in the index.
	DiffUntracked DiffKind = "untracked"
	// DiffUnmerged: the index holds a conflict (stage 1 to 3) for the path.
	DiffUnmerged DiffKind = "unmerged"
	// DiffHidden: the entry is marked assume-unchanged or skip-worktree, so a
	// git status would not look at the file; this check cannot vouch for it.
	DiffHidden DiffKind = "hidden"
	// DiffGitlink: a submodule differs: not at the recorded commit, not a
	// repository, or itself dirty (the path is then prefixed by the submodule's).
	DiffGitlink DiffKind = "gitlink"
)

// WorktreeDifference is one path that is not as HEAD has it.
type WorktreeDifference struct {
	Path   string
	Kind   DiffKind
	Detail string
}

// WorktreeStatus is the result of CheckWorktree.
type WorktreeStatus struct {
	// Head is the commit HEAD resolved to.
	Head objects.ID
	// Differences lists what differs, at most WorktreeOptions.MaxDifferences.
	Differences []WorktreeDifference
	// Truncated is set when there were more differences than were kept.
	Truncated bool
}

// Clean reports whether the work tree is identical to HEAD.
func (s *WorktreeStatus) Clean() bool { return len(s.Differences) == 0 && !s.Truncated }

// WorktreeOptions bounds CheckWorktree. A zero or negative field takes its default.
type WorktreeOptions struct {
	// MaxTracked bounds the paths of the HEAD tree and of the index (1<<20).
	MaxTracked int
	// MaxTreeWork bounds the work spent reading the trees of one commit: the
	// bytes of every distinct tree plus 4096 each (512 MiB).
	MaxTreeWork int64
	// MaxIndexBytes bounds the index file (1 GiB).
	MaxIndexBytes int64
	// MaxFileBytes bounds the size of one tracked file that is hashed (1 GiB):
	// a bigger one is an error, not skipped.
	MaxFileBytes int64
	// MaxWalk bounds the directory entries visited looking for untracked files (4<<20).
	MaxWalk int
	// MaxDifferences bounds Differences (4096).
	MaxDifferences int
	// MaxGitlinkDepth bounds the nesting of submodules followed (4).
	MaxGitlinkDepth int
	// IgnoreUntracked, when set, is asked about every untracked path (slash
	// separated, relative to the work tree): true leaves it and, for a
	// directory, everything under it out of the report. A tracked file is
	// always compared.
	IgnoreUntracked func(rel string) bool
	// MaxTotalBytes bounds everything read and hashed in one call: the index
	// files, every tracked file at its reported size (a sparse file counts in
	// full), every symlink target and every commit and tree read from an object
	// store, submodules included, in one shared budget (4 GiB). Passing it is an
	// error. A context deadline is still advised: this bounds the volume, not the
	// time a slow disk takes.
	MaxTotalBytes int64
	// MaxSubmodules bounds the submodules opened in one call, nested ones
	// included (4096): each one costs a repository open and a HEAD read even
	// when it is small.
	MaxSubmodules int
	// Objects bounds the object store; the zero value takes its defaults.
	Objects odb.Limits
	// Repo is what r was opened with. Every submodule is opened with the same
	// Limits, ownership and NoHops policy; its WorkTree is the submodule's, its
	// Confine is the work tree of the top repository r, for submodules of any
	// depth (a .git file or link that leaves it is refused: git keeps a nested
	// submodule's git directory under the top .git/modules), and its CommonDir
	// and ObjectsDir are cleared. When the top git directory lies outside the
	// top work tree (--separate-git-dir, a linked worktree), a submodule whose
	// own git directory is not inside the work tree is confined to the top git
	// directory instead (its modules/ are there); never to anything wider.
	Repo repo.Options

	spent   *int64 // bytes charged to MaxTotalBytes, shared by the submodules
	opened  *int   // submodules opened, shared likewise
	confine string // the top work tree, resolved; set by the first call
	// confineGit is the top git directory, resolved, when it lies outside the
	// top work tree (--separate-git-dir, a linked worktree); else empty.
	confineGit string
}

// charge spends n bytes of the shared budget.
func (o WorktreeOptions) charge(what string, n int64) error {
	if n < 0 || *o.spent > o.MaxTotalBytes-n {
		return fmt.Errorf("gitproto: worktree: reading %s would pass the total of %d bytes (MaxTotalBytes)", what, o.MaxTotalBytes)
	}
	*o.spent += n
	return nil
}

// worktreeBounds are the defaults of the three bounds that size what the check
// holds in memory.
type worktreeBounds struct{ treeWork, indexBytes, totalBytes int64 }

// defaultBoundsFor returns the defaults for an int of the given width. The
// budget is spent on memory, so on a 32-bit build it must stay well under the
// 2 GiB address space of a process (a version 4 index expands about 61 times,
// so 66 MB of file reaches 4 GiB of entries).
func defaultBoundsFor(intBits int) worktreeBounds {
	if intBits == 32 {
		return worktreeBounds{treeWork: 64 << 20, indexBytes: 32 << 20, totalBytes: 256 << 20}
	}
	return worktreeBounds{treeWork: 512 << 20, indexBytes: 1 << 30, totalBytes: 4 << 30}
}

func defaultBounds() worktreeBounds { return defaultBoundsFor(strconv.IntSize) }

func (o WorktreeOptions) withDefaults() WorktreeOptions {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def64 := func(v *int64, d int64) {
		if *v <= 0 {
			*v = d
		}
	}
	d := defaultBounds()
	def(&o.MaxTracked, 1<<20)
	def64(&o.MaxTreeWork, d.treeWork)
	def64(&o.MaxIndexBytes, d.indexBytes)
	def64(&o.MaxFileBytes, 1<<30)
	def(&o.MaxWalk, 4<<20)
	def(&o.MaxDifferences, 4096)
	def(&o.MaxGitlinkDepth, 4)
	def64(&o.MaxTotalBytes, d.totalBytes)
	def(&o.MaxSubmodules, 4096)
	if o.spent == nil {
		o.spent = new(int64)
	}
	if o.opened == nil {
		o.opened = new(int)
	}
	return o
}

const (
	maxTreeDepth    = 256
	maxWorktreePath = 4096
	treeOpenCost    = 4096
	maxHeadFile     = 4096
	// mapEntryCost is what one key of a map costs beyond its bytes (the string
	// header, the value and the bucket), as charged to the budget.
	mapEntryCost = 64
	// decodedEntryCost is what one decoded tree entry holds beyond its name (the
	// mode, the id and the string header).
	decodedEntryCost = 64
	// readAll asks odb for the most it allows: the store clamps it to its own
	// Limits.MaxObjectBytes, which is the real bound.
	readAll = 1<<31 - 1
)

// CheckWorktree reports whether the work tree of r is identical to HEAD, with
// every tracked file hashed. r must have a work tree and the SHA-1 object
// format (repo.Open refuses SHA-256). An error means no answer: the caller must
// not treat it as clean.
func CheckWorktree(ctx context.Context, r *repo.Repository, opt WorktreeOptions) (*WorktreeStatus, error) {
	return checkWorktree(ctx, r, opt.withDefaults(), 0, nil)
}

// checkWorktree checks r. sub, when not nil, is the handle on r's work tree that
// the caller already holds (opened beneath the parent's); it is closed here.
func checkWorktree(ctx context.Context, r *repo.Repository, opt WorktreeOptions, depth int, sub *os.Root) (*WorktreeStatus, error) {
	if sub != nil {
		defer sub.Close()
	}
	if r.WorkTree == "" || r.Bare {
		return nil, errors.New("gitproto: worktree: the repository has no work tree")
	}
	if err := checkFilesBackendCharged(r, opt.charge); err != nil {
		var br budgetRefusal
		if errors.As(err, &br) {
			return nil, br.err
		}
		return nil, fmt.Errorf("gitproto: worktree: ref storage is not the files backend: %w", err)
	}
	head, err := resolveHead(r, opt)
	if err != nil {
		return nil, err
	}
	// The pack indexes the store holds in memory come out of the shared budget
	// too: its bounds are clamped to what is left, and what it held is charged.
	lim := opt.Objects
	left := max(opt.MaxTotalBytes-*opt.spent, 1)
	// An unset bound keeps the store's own default (which fits the address
	// space), so only a smaller remainder lowers it.
	if lim.MaxIdxBytes <= 0 {
		lim.MaxIdxBytes = odb.DefaultMaxIdxBytes()
	}
	lim.MaxIdxBytes = min(lim.MaxIdxBytes, left)
	if lim.MaxIdxTotalBytes <= 0 {
		lim.MaxIdxTotalBytes = 2 * lim.MaxIdxBytes
	}
	lim.MaxIdxTotalBytes = min(lim.MaxIdxTotalBytes, left)
	store, err := r.ObjectsContext(ctx, lim)
	if err != nil {
		return nil, fmt.Errorf("gitproto: worktree: object store: %w", err)
	}
	defer store.Close()
	// What the store holds of its pack indexes is charged as soon as it is
	// open, before any object is read; what it loads later is charged by the
	// difference.
	idxCharged := int64(0)
	chargeIdx := func() error {
		n := wtSeam.idxBytes(store)
		if err := opt.charge("pack indexes", max(n-idxCharged, 0)); err != nil {
			return err
		}
		idxCharged = max(n, idxCharged)
		return nil
	}
	// The store opened under bounds clamped to what is left, so this first
	// charge is not refused with a real store; it is kept as a refusal (a test
	// forces it through the seam) so the reads below start from the budget that
	// remains whatever the store reports.
	if err := chargeIdx(); err != nil {
		return nil, err
	}

	tree, err := commitTree(ctx, store, head, opt)
	if err != nil {
		return nil, err
	}
	want, err := flattenTree(ctx, store, tree, opt)
	if err != nil {
		return nil, err
	}
	if err := chargeIdx(); err != nil {
		return nil, err
	}
	// The store is not read again. It is closed here and not on return because
	// compare checks the submodules, each with a store of its own: the pack
	// indexes and delta bases of every level would be held at once.
	store.Close()
	have, err := readIndex(ctx, r, opt)
	if err != nil {
		return nil, err
	}

	root := sub
	if root == nil {
		root, err = os.OpenRoot(r.WorkTree)
		if err != nil {
			return nil, fmt.Errorf("gitproto: worktree: %w", err)
		}
		defer root.Close()
	}
	c := &wtCheck{ctx: ctx, r: r, root: root, opt: opt, depth: depth, okDirs: map[string]bool{"": true}}
	c.st.Head = head
	if err := c.compare(want, have); err != nil {
		return nil, err
	}
	if err := c.untracked(have); err != nil {
		return nil, err
	}
	return &c.st, nil
}

// ---- HEAD ----

// resolveHead follows HEAD to a commit id through the ref files only.
func resolveHead(r *repo.Repository, opt WorktreeOptions) (objects.ID, error) {
	name := "HEAD"
	for i := 0; i <= maxSymrefDepth; i++ {
		b, err := r.ReadFile(name, maxHeadFile)
		if errors.Is(err, fs.ErrNotExist) && name != "HEAD" {
			return packedHead(r, name, opt)
		}
		if err != nil {
			return objects.ID{}, fmt.Errorf("gitproto: worktree: reading %s: %w", name, err)
		}
		if err := opt.charge("a ref file", int64(len(b))); err != nil {
			return objects.ID{}, err
		}
		target, id, err := parseRefContent(b)
		if err != nil {
			return objects.ID{}, fmt.Errorf("gitproto: worktree: %s is not a ref this reader understands", name)
		}
		if target == "" {
			return packfile.ParseID(id) // parseRefContent checked ValidOID
		}
		name = target
	}
	return objects.ID{}, errors.New("gitproto: worktree: symbolic ref chain too deep")
}

// packedHead looks name up in packed-refs, scanning in place: one pass, no
// per-line allocation, however many lines (or newlines) the file holds.
//
// The file is read in the shared budget (a submodule reads its own), so the
// read is cut at what is left of it and then charged.
func packedHead(r *repo.Repository, name string, opt WorktreeOptions) (objects.ID, error) {
	limit := int64(maxPackedRefsBytes)
	left := max(opt.MaxTotalBytes-*opt.spent, 0)
	// One byte more than is left is read, so that a file that does not fit is
	// seen to be larger than what is left and refused by the charge below.
	b, err := r.ReadFile("packed-refs", min(limit, min(left, math.MaxInt64-1)+1))
	if errors.Is(err, fs.ErrNotExist) {
		return objects.ID{}, ErrUnbornHead
	}
	if errors.Is(err, packfile.ErrLimit) && left < limit {
		return objects.ID{}, fmt.Errorf("gitproto: worktree: packed-refs is larger than what is left of the total of %d bytes (MaxTotalBytes)", opt.MaxTotalBytes)
	}
	if err != nil {
		return objects.ID{}, fmt.Errorf("gitproto: worktree: reading packed-refs: %w", refRead(err, "packed-refs"))
	}
	if err := opt.charge("packed-refs", int64(len(b))); err != nil {
		return objects.ID{}, err
	}
	if id, ok := lookupPacked(b, name); ok {
		return packfile.ParseID(id)
	}
	return objects.ID{}, ErrUnbornHead
}

// lookupPacked finds name in the contents of a packed-refs file. Lines starting
// with "#" or "^" are not records.
func lookupPacked(b []byte, name string) (string, bool) {
	for len(b) > 0 {
		line, rest, _ := bytes.Cut(b, []byte("\n"))
		b = rest
		if len(line) > 41 && line[40] == ' ' && string(line[41:]) == name && ValidOID(string(line[:40])) {
			return string(line[:40]), true
		}
	}
	return "", false
}

// readBounded is the number of bytes a read may return when it is paid out of
// the shared budget: what is left, plus one byte, so that an object that does not
// fit is seen to be larger than what is left (the store refuses it from the size
// in its header, before it inflates anything) and is refused as a budget error.
func readBounded(opt WorktreeOptions, limit int64) int64 {
	left := max(opt.MaxTotalBytes-*opt.spent, 0)
	return min(limit, min(left, math.MaxInt64-1)+1)
}

// readObject reads the object id, never more than what is left of the budget.
func readObject(ctx context.Context, s *odb.Store, id objects.ID, what string, opt WorktreeOptions) (packfile.Type, []byte, error) {
	b := readBounded(opt, readAll)
	t, data, err := s.Read(ctx, id, int(b))
	if errors.Is(err, packfile.ErrLimit) && b < readAll {
		// Either what is left of the budget or the store's own object bound
		// stopped the read: both are limits, and neither answer was read.
		return 0, nil, fmt.Errorf("gitproto: worktree: reading %s would pass the total of %d bytes (MaxTotalBytes) or the object bound: %w", what, opt.MaxTotalBytes, err)
	}
	return t, data, err
}

func commitTree(ctx context.Context, s *odb.Store, id objects.ID, opt WorktreeOptions) (objects.ID, error) {
	t, data, err := readObject(ctx, s, id, "a commit", opt)
	if err != nil {
		return objects.ID{}, fmt.Errorf("gitproto: worktree: commit %s: %w", id, err)
	}
	if err := opt.charge("a commit", int64(len(data))); err != nil {
		return objects.ID{}, err
	}
	if t != packfile.Commit {
		return objects.ID{}, fmt.Errorf("gitproto: worktree: HEAD %s is a %s, not a commit", id, t)
	}
	if _, err := packfile.ParseObject(t, data); err != nil {
		return objects.ID{}, fmt.Errorf("gitproto: worktree: commit %s: %w", id, err)
	}
	c, err := objects.DecodeCommit(data)
	if err != nil {
		return objects.ID{}, fmt.Errorf("gitproto: worktree: commit %s: %w", id, err)
	}
	return c.Tree, nil
}

// ---- trees ----

type wtEntry struct {
	mode objects.Mode
	id   objects.ID
}

// flattenTree lists every blob, symlink and gitlink under the tree, recursively,
// as `git ls-tree -r` does. A tree reachable by many paths (a DAG) is read,
// verified and decoded once; the work on distinct trees is budgeted, each costing
// its size plus the price of opening one, so a tree bomb is refused instead of
// being read to exhaustion.
func flattenTree(ctx context.Context, s *odb.Store, root objects.ID, opt WorktreeOptions) (map[string]wtEntry, error) {
	out := map[string]wtEntry{}
	decoded := map[objects.ID][]objects.Entry{}
	var work int64
	total := 0
	var walk func(id objects.ID, prefix string, depth int) error
	walk = func(id objects.ID, prefix string, depth int) error {
		if depth > maxTreeDepth {
			return fmt.Errorf("gitproto: worktree: tree deeper than %d levels", maxTreeDepth)
		}
		es, ok := decoded[id]
		if !ok {
			t, data, err := readObject(ctx, s, id, "a tree", opt)
			if err != nil {
				return fmt.Errorf("gitproto: worktree: tree %s: %w", id, err)
			}
			if err := opt.charge("a tree", int64(len(data))); err != nil {
				return err
			}
			if t != packfile.Tree {
				return fmt.Errorf("gitproto: worktree: object %s is a %s, not a tree", id, t)
			}
			if work += int64(len(data)) + treeOpenCost; work > opt.MaxTreeWork {
				return fmt.Errorf("gitproto: worktree: trees worth more than %d bytes of work: not read", opt.MaxTreeWork)
			}
			if _, err := packfile.ParseObject(t, data); err != nil {
				return fmt.Errorf("gitproto: worktree: tree %s: %w", id, err)
			}
			tr, err := wtSeam.decodeTree(data)
			if err != nil {
				return fmt.Errorf("gitproto: worktree: tree %s: %w", id, err)
			}
			es = tr.Entries
			// The decoded entries stay in the cache until the walk ends: what
			// they hold beyond the tree's own bytes is paid for.
			if err := opt.charge("decoded tree entries", decodedTreeCost(es)); err != nil {
				return err
			}
			decoded[id] = es
		}
		for _, e := range es {
			if err := ctx.Err(); err != nil {
				return err
			}
			if total++; total > opt.MaxTracked {
				return fmt.Errorf("gitproto: worktree: more than %d paths in the HEAD tree", opt.MaxTracked)
			}
			p := prefix + e.Name
			if len(p) > maxWorktreePath {
				return fmt.Errorf("gitproto: worktree: path of more than %d bytes in the tree", maxWorktreePath)
			}
			// Every listing of a tree builds the path again, whether or not the
			// tree was decoded before, so each is paid for.
			if err := opt.charge("a tree path", int64(len(p))); err != nil {
				return err
			}
			m := e.Mode.Canonical()
			switch {
			case m.IsDir():
				if err := walk(e.ID, p+"/", depth+1); err != nil {
					return err
				}
			case m == objects.ModeRegular || m == objects.ModeExecutable || m == objects.ModeSymlink || m == objects.ModeSubmodule:
				out[p] = wtEntry{m, e.ID}
			default:
				return fmt.Errorf("gitproto: worktree: %q has mode %s", p, e.Mode)
			}
		}
		return nil
	}
	if err := walk(root, "", 0); err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(out))
	for p := range out {
		paths = append(paths, p)
	}
	if err := checkPathClashes(ctx, paths, opt); err != nil {
		return nil, err
	}
	return out, nil
}

// decodedTreeCost is what the decoded entries of a tree hold in memory: one
// objects.Entry each and the bytes of its name.
func decodedTreeCost(es []objects.Entry) int64 {
	n := int64(len(es)) * decodedEntryCost
	for _, e := range es {
		n += int64(len(e.Name))
	}
	return n
}

// foldPath is the name a case-insensitive file system (APFS, HFS+, NTFS by
// default) gives a path: case folded, with the code points HFS+ ignores dropped.
// Unicode normalisation is not applied; the per-component lstat of the disk
// check is what covers a spelling this misses.
func foldPath(p string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x206a && r <= 0x206f || r == 0xfeff {
			return -1
		}
		return r
	}, p))
}

// checkPathClashes refuses a set of paths that no case-insensitive checkout can
// hold as written: two paths with one folded name, or a path that is a file,
// symlink or gitlink in one place and a directory in another (`SUB` the symlink
// next to `sub/x`). On such a file system the disk keeps only one of them, and a
// symlink that took the place of a directory would make every file "below" it a
// read of whatever it points to.
//
// What the two maps hold (every folded path, and every distinct folded directory
// of them) is charged to the budget, and the context is read at every path.
func checkPathClashes(ctx context.Context, paths []string, opt WorktreeOptions) error {
	// The caller builds paths from a map: sort, so the pair named in the error
	// (and which clash is reported first) is the same on every run.
	if err := opt.charge("the path table", int64(len(paths))*mapEntryCost); err != nil {
		return err
	}
	paths = slices.Clone(paths)
	slices.Sort(paths)
	leaves := make(map[string]string, len(paths))
	dirs := make(map[string]string)
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		f := foldPath(p)
		if other, dup := leaves[f]; dup {
			return fmt.Errorf("gitproto: worktree: paths %q and %q are one name on a case-insensitive file system", other, p)
		}
		if err := opt.charge("the path table", int64(len(f))); err != nil {
			return err
		}
		leaves[f] = p
		for i := 0; i < len(f); i++ {
			if f[i] == '/' {
				if _, ok := dirs[f[:i]]; !ok {
					if err := opt.charge("the path table", int64(i)+mapEntryCost); err != nil {
						return err
					}
					dirs[f[:i]] = p
				}
			}
		}
	}
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		f := foldPath(p)
		if q, ok := dirs[f]; ok {
			return fmt.Errorf("gitproto: worktree: path %q is a file or link, and a directory of %q, on a case-insensitive file system", p, q)
		}
	}
	return nil
}

// ---- index ----

func readIndex(ctx context.Context, r *repo.Repository, opt WorktreeOptions) ([]index.Entry, error) {
	// The read is cut at what is left of the budget (plus one byte), so that an
	// index that does not fit is refused from its size, before it is read.
	bound := readBounded(opt, opt.MaxIndexBytes)
	b, err := r.ReadFile("index", bound)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil // git reads a missing index as an empty one
	case errors.Is(err, packfile.ErrLimit) && bound < opt.MaxIndexBytes:
		return nil, fmt.Errorf("gitproto: worktree: reading the index would pass the total of %d bytes (MaxTotalBytes)", opt.MaxTotalBytes)
	case errors.Is(err, packfile.ErrLimit):
		return nil, fmt.Errorf("gitproto: worktree: index larger than %d bytes", opt.MaxIndexBytes)
	case err != nil:
		return nil, fmt.Errorf("gitproto: worktree: reading the index: %w", err)
	}
	if err := opt.charge("the index", int64(len(b))); err != nil {
		return nil, err
	}
	// The parsed entries can hold far more than the file (a version 4 index
	// stores each path as a suffix of the last), so what Parse may build is what
	// is left of the budget, and what it built is charged.
	// A spent budget leaves Parse a bound of one byte, which any entry exceeds,
	// so the default bound of Parse is never the one that applies.
	// One byte more than is left is allowed to Parse, so that entries that do
	// not fit are seen to hold more than what is left and refused by the charge
	// below.
	left := min(max(opt.MaxTotalBytes-*opt.spent, 0), math.MaxInt64-1) + 1
	es, err := index.Parse(b, index.Limits{MaxEntries: opt.MaxTracked, MaxPath: maxWorktreePath, MaxBytes: left})
	if err != nil {
		return nil, fmt.Errorf("gitproto: worktree: %w", err)
	}
	held := int64(len(es)) * index.EntryOverhead
	paths := make([]string, 0, len(es))
	for _, e := range es {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := validIndexPath(e.Path); err != nil {
			return nil, err
		}
		held += int64(len(e.Path))
		if e.Stage == 0 {
			paths = append(paths, e.Path)
		}
	}
	if err := opt.charge("the index entries", held); err != nil {
		return nil, err
	}
	if err := checkPathClashes(ctx, paths, opt); err != nil {
		return nil, err
	}
	return es, nil
}

// validIndexPath refuses what git never stores: an empty, "." or ".." component,
// a leading or trailing "/", and any spelling of ".git"; and a path of more
// components than a tree of maxTreeDepth levels holds.
func validIndexPath(p string) error {
	n := 0
	for rest, more := p, true; more; {
		var c string
		c, rest, more = strings.Cut(rest, "/")
		if c == "" || c == "." || c == ".." || packfile.IsDotGit(c) {
			return fmt.Errorf("gitproto: worktree: index path %q has a component git never stores", p)
		}
		if n++; n > maxTreeDepth+1 {
			return fmt.Errorf("gitproto: worktree: index path of more than %d components", maxTreeDepth+1)
		}
	}
	return nil
}

// ---- comparison ----

type wtCheck struct {
	ctx    context.Context
	r      *repo.Repository
	root   *os.Root
	opt    WorktreeOptions
	depth  int
	st     WorktreeStatus
	okDirs map[string]bool // parents already seen to be real directories
	// stop is set when the differences are capped; the work ends there.
	stop bool
}

func (c *wtCheck) add(p string, k DiffKind, detail string) {
	if len(c.st.Differences) >= c.opt.MaxDifferences {
		c.st.Truncated = true
		c.stop = true
		return
	}
	c.st.Differences = append(c.st.Differences, WorktreeDifference{Path: p, Kind: k, Detail: detail})
}

func (c *wtCheck) compare(want map[string]wtEntry, have []index.Entry) error {
	seen := make(map[string]bool, len(have))
	for _, e := range have {
		if c.stop {
			return nil
		}
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if e.Stage != 0 {
			c.add(e.Path, DiffUnmerged, fmt.Sprintf("stage %d", e.Stage))
			continue
		}
		mode := objects.Mode(e.Mode)
		switch mode {
		case objects.ModeRegular, objects.ModeExecutable, objects.ModeSymlink, objects.ModeSubmodule:
		default:
			return fmt.Errorf("gitproto: worktree: index entry %q has mode %o", e.Path, e.Mode)
		}
		seen[e.Path] = true
		id := objects.ID(e.ID)
		if e.IntentToAdd {
			c.add(e.Path, DiffStaged, "intent to add")
		} else if w, ok := want[e.Path]; !ok {
			c.add(e.Path, DiffStaged, "added")
		} else if w.mode != mode || w.id != id {
			c.add(e.Path, DiffStaged, "changed")
		}
		if e.AssumeValid || e.SkipWorktree {
			c.add(e.Path, DiffHidden, "assume-unchanged or skip-worktree")
		}
		if err := c.disk(e.Path, mode, id); err != nil {
			return err
		}
	}
	// Sorted: Differences is capped, so which paths are listed must not depend
	// on map order.
	for _, p := range slices.Sorted(maps.Keys(want)) {
		if !seen[p] && !c.stop {
			c.add(p, DiffStaged, "removed")
		}
	}
	return nil
}

// wtSeam holds the calls a test replaces to make an I/O error happen where a
// real file system produces one only by a race or a hardware fault. Production
// code never changes it.
var wtSeam = struct {
	decodeTree  func([]byte) (*objects.TreeObject, error)
	lstat       func(*os.Root, string) (fs.FileInfo, error)
	readlink    func(*os.Root, string) (string, error)
	computeHash func(objects.Algo, objects.Type, []byte) (objects.ID, error)
	statFile    func(*os.File) (fs.FileInfo, error)
	newHasher   func(objects.Algo, objects.Type, int64) (*objects.Hasher, error)
	body        func(io.Reader) io.Reader
	readNames   func(*os.File, int) ([]string, error)
	openRepo    func(string, repo.Options) (*repo.Repository, error)
	openRoot    func(*os.Root, string) (*os.Root, error)
	readDir     func(*os.File, int) ([]fs.DirEntry, error)
	idxBytes    func(*odb.Store) int64
}{
	idxBytes:    (*odb.Store).IdxBytes,
	readDir:     func(f *os.File, n int) ([]fs.DirEntry, error) { return f.ReadDir(n) },
	openRepo:    repo.Open,
	openRoot:    func(r *os.Root, p string) (*os.Root, error) { return r.OpenRoot(p) },
	decodeTree:  objects.DecodeTree,
	lstat:       func(r *os.Root, p string) (fs.FileInfo, error) { return r.Lstat(p) },
	readlink:    func(r *os.Root, p string) (string, error) { return r.Readlink(p) },
	computeHash: objects.ComputeHash,
	statFile:    func(f *os.File) (fs.FileInfo, error) { return f.Stat() },
	newHasher:   objects.NewHasher,
	body:        func(r io.Reader) io.Reader { return r },
	readNames:   func(f *os.File, n int) ([]string, error) { return f.Readdirnames(n) },
}

// parentsOK reports whether every parent directory of p is a real directory:
// not a symlink, which would make a read "of p" a read of its target.
func (c *wtCheck) parentsOK(p string) (bool, error) {
	for i := 0; i < len(p); i++ {
		if p[i] != '/' {
			continue
		}
		dir := p[:i]
		if c.okDirs[dir] {
			continue
		}
		fi, err := wtSeam.lstat(c.root, dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("gitproto: worktree: %w", err)
		}
		if !fi.IsDir() {
			return false, nil
		}
		c.okDirs[dir] = true
	}
	return true, nil
}

// disk compares the file at p with what the index says it is.
func (c *wtCheck) disk(p string, mode objects.Mode, id objects.ID) error {
	ok, err := c.parentsOK(p)
	if err != nil {
		return err
	}
	if !ok {
		c.add(p, DiffType, "a parent is missing or is not a directory")
		return nil
	}
	fi, err := c.root.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		c.add(p, DiffMissing, "")
		return nil
	}
	if err != nil {
		return fmt.Errorf("gitproto: worktree: %w", err)
	}
	switch m := fi.Mode(); {
	case mode == objects.ModeSubmodule:
		if !fi.IsDir() {
			c.add(p, DiffType, "a submodule is not a directory")
			return nil
		}
		return c.gitlink(p, id)
	case m&fs.ModeSymlink != 0:
		if mode != objects.ModeSymlink {
			c.add(p, DiffType, "a symlink where a file is tracked")
			return nil
		}
		target, err := wtSeam.readlink(c.root, p)
		if err != nil {
			return fmt.Errorf("gitproto: worktree: %w", err)
		}
		if int64(len(target)) > c.opt.MaxFileBytes {
			return fmt.Errorf("gitproto: worktree: symlink %q target over %d bytes", p, c.opt.MaxFileBytes)
		}
		if err := c.opt.charge("a symlink target", int64(len(target))); err != nil {
			return err
		}
		got, err := wtSeam.computeHash(objects.SHA1, packfile.Blob, []byte(target))
		if err != nil {
			return err
		}
		if got != id {
			c.add(p, DiffModified, "symlink target")
		}
	case m.IsRegular():
		if mode == objects.ModeSymlink {
			c.add(p, DiffType, "a file where a symlink is tracked")
			return nil
		}
		// The lstat only chose the branch; what is compared is read from the
		// handle that hashFile opened and verified to be that same file.
		got, hm, err := c.hashFile(p, fi)
		if err != nil {
			return err
		}
		if runtime.GOOS != "windows" && (hm&0o100 != 0) != (mode == objects.ModeExecutable) {
			c.add(p, DiffModified, "executable bit")
		}
		if got != id {
			c.add(p, DiffModified, "content")
		}
	default:
		c.add(p, DiffType, "not a regular file, symlink or directory: "+m.Type().String())
	}
	return nil
}

// hashFile hashes the file at p as a blob. The file is opened without ever
// blocking (a FIFO swapped in after the lstat opens at once and is refused),
// must still be the file that was lstat-ed, and must be read to exactly the size
// it reported.
//
// It also returns the mode of the handle, which is what the caller must judge
// (the executable bit), never the lstat taken before the open. The size charged
// to the budget is the size read from the handle, and the read must deliver
// exactly that many bytes, so on every answer the bytes charged are the bytes
// read.
func (c *wtCheck) hashFile(p string, lst fs.FileInfo) (objects.ID, fs.FileMode, error) {
	f, err := c.root.OpenFile(p, os.O_RDONLY|nonblock.Flag, 0)
	if err != nil {
		return objects.ID{}, 0, fmt.Errorf("gitproto: worktree: %w", err)
	}
	defer f.Close()
	fi, err := wtSeam.statFile(f)
	if err != nil {
		return objects.ID{}, 0, fmt.Errorf("gitproto: worktree: %w", err)
	}
	if !nonblock.IsRegular(fi) || !os.SameFile(fi, lst) {
		return objects.ID{}, 0, fmt.Errorf("gitproto: worktree: %q changed while it was read", p)
	}
	size := fi.Size()
	if size > c.opt.MaxFileBytes {
		return objects.ID{}, 0, fmt.Errorf("gitproto: worktree: %q is %d bytes, over %d", p, size, c.opt.MaxFileBytes)
	}
	if err := c.opt.charge(fmt.Sprintf("%q", p), size); err != nil {
		return objects.ID{}, 0, err
	}
	h, err := wtSeam.newHasher(objects.SHA1, packfile.Blob, size)
	if err != nil {
		return objects.ID{}, 0, err
	}
	n, err := io.Copy(h, io.LimitReader(&ctxReader{c.ctx, wtSeam.body(f)}, size+1))
	if err != nil {
		return objects.ID{}, 0, fmt.Errorf("gitproto: worktree: %q: %w", p, err)
	}
	if n != size {
		return objects.ID{}, 0, fmt.Errorf("gitproto: worktree: %q is not %d bytes any more", p, size)
	}
	id, err := h.Sum()
	return id, fi.Mode(), err
}

// ctxReader stops a long read when the context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// gitlink checks a submodule: absent content is an uninitialised one (clean, as
// git status finds it); otherwise it must be a repository whose HEAD is the
// recorded commit and whose own work tree is clean, by the same reader.
func (c *wtCheck) gitlink(p string, id objects.ID) error {
	f, err := openDir(c.root, p)
	if err != nil {
		return fmt.Errorf("gitproto: worktree: %w", err)
	}
	names, err := wtSeam.readNames(f, 2)
	f.Close()
	if err != nil && err != io.EOF {
		return fmt.Errorf("gitproto: worktree: %w", err)
	}
	if len(names) == 0 {
		return nil
	}
	gi, err := c.root.Lstat(p + "/.git")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			c.add(p, DiffGitlink, "the directory has content but is not a repository")
			return nil
		}
		return fmt.Errorf("gitproto: worktree: %w", err)
	}
	if gi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("gitproto: worktree: submodule %q: .git is a symbolic link", p)
	}
	if c.depth >= c.opt.MaxGitlinkDepth {
		return fmt.Errorf("gitproto: worktree: submodules nested deeper than %d", c.opt.MaxGitlinkDepth)
	}
	if *c.opt.opened >= c.opt.MaxSubmodules {
		return fmt.Errorf("gitproto: worktree: more than %d submodules (MaxSubmodules)", c.opt.MaxSubmodules)
	}
	*c.opt.opened++
	sub, subRoot, err := c.openSubmodule(p)
	if err != nil {
		return err
	}
	defer sub.Close()
	subOpt := c.opt // openSubmodule has set its confine
	if ignore := c.opt.IgnoreUntracked; ignore != nil {
		// the callback is documented to see paths relative to the top work tree
		subOpt.IgnoreUntracked = func(rel string) bool { return ignore(p + "/" + rel) }
	}
	st, err := checkWorktree(c.ctx, sub, subOpt, c.depth+1, subRoot)
	if err != nil {
		return fmt.Errorf("submodule %q: %w", p, err)
	}
	if st.Head != id {
		c.add(p, DiffGitlink, fmt.Sprintf("at %s, recorded %s", st.Head, id))
	}
	for _, d := range st.Differences {
		c.add(p+"/"+d.Path, d.Kind, d.Detail)
	}
	if st.Truncated {
		c.st.Truncated = true
		c.stop = true
	}
	return nil
}

// openSubmodule opens the repository of the submodule at p with the caller's
// options, confined to the top work tree (whatever the nesting: git keeps the
// git directory of a nested submodule under the top .git/modules). The path is
// opened by name, so it must not pass through a link (a directory swapped for
// one is refused). The work tree is held through a handle opened beneath the
// parent's, which is checked to be the directory that was seen, and the path
// must still name that directory once the repository is open. The caller owns
// both results.
func (c *wtCheck) openSubmodule(p string) (*repo.Repository, *os.Root, error) {
	base, err := filepath.EvalSymlinks(c.r.WorkTree)
	if err != nil {
		return nil, nil, fmt.Errorf("gitproto: worktree: %w", err)
	}
	if c.opt.confine == "" {
		c.opt.confine = base // the top repository
		gd, err := filepath.EvalSymlinks(c.r.GitDir)
		if err != nil {
			return nil, nil, fmt.Errorf("gitproto: worktree: %w", err)
		}
		if rel, err := filepath.Rel(base, gd); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			c.opt.confineGit = gd
		}
	}
	dir := filepath.Join(base, filepath.FromSlash(p))
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("gitproto: worktree: submodule %q: %w", p, err)
	}
	if real != dir {
		return nil, nil, fmt.Errorf("gitproto: worktree: submodule %q is reached through a symbolic link", p)
	}
	seen, err := c.root.Lstat(p)
	if err != nil {
		return nil, nil, fmt.Errorf("gitproto: worktree: %w", err)
	}
	sroot, err := wtSeam.openRoot(c.root, p)
	if err != nil {
		return nil, nil, fmt.Errorf("gitproto: worktree: submodule %q: %w", p, err)
	}
	held, err := sroot.Stat(".")
	if err != nil || !os.SameFile(seen, held) {
		sroot.Close()
		return nil, nil, fmt.Errorf("gitproto: worktree: submodule %q changed while it was opened", p)
	}
	o := c.opt.Repo
	o.WorkTree = dir
	o.Confine = c.opt.confine
	o.CommonDir = ""
	o.ObjectsDir = ""
	sub, err := wtSeam.openRepo(filepath.Join(dir, ".git"), o)
	if err != nil && c.opt.confineGit != "" && errors.Is(err, repo.ErrConfined) {
		// The git directory is not inside the work tree: it may be under the top
		// git directory, which is then the whole confinement. The gitfile itself
		// is read through the handle held on the submodule (so it cannot leave
		// the work tree) and the directory it names is opened under the narrower
		// confinement.
		//
		// The work tree lies outside that confinement, so it is not named to the
		// repository package: the git directory is opened as its own common
		// directory (which also keeps core.worktree from being followed out of
		// the confinement), and the work tree, already held through sroot, is
		// set on the result.
		if gd, gerr := c.gitfileTarget(sroot, dir); gerr == nil {
			o.Confine = c.opt.confineGit
			o.WorkTree = ""
			o.CommonDir = gd
			sub, err = wtSeam.openRepo(gd, o)
			if err == nil {
				sub.WorkTree = dir
				sub.Bare = false
			}
		} else {
			err = fmt.Errorf("%w (its gitfile: %v)", err, gerr)
		}
	}
	if err != nil {
		sroot.Close()
		return nil, nil, fmt.Errorf("gitproto: worktree: submodule %q: %w", p, err)
	}
	now, err := os.Lstat(dir)
	if err != nil || !os.SameFile(seen, now) {
		sub.Close()
		sroot.Close()
		return nil, nil, fmt.Errorf("gitproto: worktree: submodule %q changed while it was opened", p)
	}
	return sub, sroot, nil
}

// openDir opens the directory name below root for listing. It never blocks (a
// FIFO swapped in for the directory opens at once), and what was opened, judged
// on the handle, must be a directory.
func openDir(root *os.Root, name string) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|nonblock.Flag, 0)
	if err != nil {
		return nil, err
	}
	fi, err := wtSeam.statFile(f)
	if err == nil && !fi.IsDir() {
		err = fmt.Errorf("%q is not a directory any more", name)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// maxGitfile bounds the `.git` file of a submodule.
const maxGitfile = 4096

// gitfileTarget reads the `.git` gitfile of the submodule held by sroot, at
// most maxGitfile bytes of it, and returns the directory it names, made absolute
// against dir. The file is opened once, without blocking, and judged on that
// handle: it must be a regular file of a usable size, and the read stops at the
// bound however the file grows.
func (c *wtCheck) gitfileTarget(sroot *os.Root, dir string) (string, error) {
	f, err := sroot.OpenFile(".git", os.O_RDONLY|nonblock.Flag, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := wtSeam.statFile(f)
	if err != nil {
		return "", err
	}
	if !nonblock.IsRegular(fi) || fi.Size() > maxGitfile {
		return "", errors.New("not a gitfile of a usable size")
	}
	b, err := io.ReadAll(io.LimitReader(wtSeam.body(f), maxGitfile+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxGitfile {
		return "", errors.New("not a gitfile of a usable size")
	}
	return parseGitfile(b, dir)
}

// The platform rules of parseGitfile; variables so that a test on any platform
// can apply the Windows ones.
var (
	gitfileWindows = runtime.GOOS == "windows"
	gitfileVolume  = filepath.VolumeName
)

// parseGitfile returns the directory a gitfile names, made absolute against dir.
// As git does (read_gitfile_gently), a file that does not start with "gitdir: "
// is not a gitfile.
func parseGitfile(b []byte, dir string) (string, error) {
	t, ok := strings.CutPrefix(strings.TrimRight(string(b), "\r\n"), "gitdir: ")
	if !ok {
		return "", errors.New("not a gitfile: no \"gitdir: \" prefix")
	}
	if t == "" || strings.ContainsRune(t, 0) || strings.ContainsAny(t, "\r\n") {
		return "", errors.New("not a gitfile: no usable path")
	}
	switch {
	case gitfileWindows && winpath.Rooted(t):
		// Absolute to git, which gives it the current drive; that of dir is the
		// one git has when it runs in the work tree.
		t = gitfileVolume(dir) + t
	case !filepath.IsAbs(t):
		t = filepath.Join(dir, t)
	}
	return filepath.Clean(t), nil
}

// ---- untracked files ----

// untracked walks the work tree and reports every file that is not in the
// index. The walk never follows a symlink: a symlink is itself an untracked
// file, and `.git` of the top level is the repository, not content.
func (c *wtCheck) untracked(have []index.Entry) error {
	files := make(map[string]bool, len(have))
	for _, e := range have {
		files[e.Path] = true
	}
	visited := 0
	var walk func(dir string, level int) error
	walk = func(dir string, level int) error {
		// one descriptor stays open per level, so the depth is bounded
		if level > maxTreeDepth {
			return fmt.Errorf("gitproto: worktree: directories nested deeper than %d", maxTreeDepth)
		}
		name := dir
		if name == "" {
			name = "."
		}
		f, err := openDir(c.root, name)
		if err != nil {
			return fmt.Errorf("gitproto: worktree: %w", err)
		}
		defer f.Close()
		for !c.stop {
			ents, err := wtSeam.readDir(f, 256)
			for _, e := range ents {
				if visited++; visited > c.opt.MaxWalk {
					return fmt.Errorf("gitproto: worktree: more than %d directory entries", c.opt.MaxWalk)
				}
				if c.stop {
					return nil
				}
				if err := c.ctx.Err(); err != nil {
					return err
				}
				n := e.Name()
				if dir == "" && n == ".git" {
					continue
				}
				p := path.Join(dir, n)
				if len(p) > maxWorktreePath {
					return fmt.Errorf("gitproto: worktree: path of more than %d bytes on disk", maxWorktreePath)
				}
				if files[p] {
					continue // compared by the tracked pass, whatever its type
				}
				if c.opt.IgnoreUntracked != nil && c.opt.IgnoreUntracked(p) {
					continue
				}
				if packfile.IsDotGit(n) {
					c.add(p, DiffUntracked, "a .git spelling")
					continue
				}
				if e.Type()&fs.ModeSymlink == 0 && e.IsDir() {
					if err := walk(p, level+1); err != nil {
						return err
					}
					continue
				}
				c.add(p, DiffUntracked, "")
			}
			if err == io.EOF {
				return nil // the end of the directory
			}
			if err != nil {
				return fmt.Errorf("gitproto: worktree: %w", err)
			}
		}
		return nil
	}
	return walk("", 0)
}
