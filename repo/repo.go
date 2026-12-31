// Package repo opens a git repository without the git binary: it validates the
// git directory, follows one gitfile and one commondir hop, checks ownership
// (safe.directory) and the repository format, and holds the os.Root handles it
// validated, so that the object store is opened on the checked directories and
// not on paths that could have been swapped since.
//
// The package never reads the environment and never starts a process. It is
// designed for servers that host hostile repositories: every read is bounded,
// a FIFO or device where a file belongs is refused without blocking, and with
// Options.Confine nothing resolves outside one directory.
package repo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-vcs/gitproto/internal/gitconfig"
	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/odb"
)

// Repository is an opened repository. Its paths are absolute and cleaned, for
// logs and for building file names; the handles it holds are what it was
// validated through. Close it.
type Repository struct {
	GitDir     string // the per-worktree directory ($GIT_DIR)
	CommonDir  string // == GitDir unless GitDir is a linked worktree's
	WorkTree   string // "" when bare or when none was named
	ObjectsDir string // CommonDir/objects unless Options.ObjectsDir

	Bare               bool // core.bare, else the name rule (not ".git" = bare); never for a linked worktree
	Linked             bool // GitDir has a commondir
	WorkTreeFromConfig bool // core.worktree chose WorkTree (servers should log it)
	InsideGitDir       bool // Discover started inside the git dir itself (step 2b of the walk)

	FormatVersion int               // core.repositoryformatversion: 0 or 1
	Extensions    map[string]string // extensions.* as read, keys lower-cased

	// GitFile is the `.git` file a linked worktree's gitdir file names ("" when
	// there is none), made absolute. BackLinkMismatch reports that, given
	// Options.WorkTree, it is not WorkTree/.git: git-worktree(1) uses the link
	// for prune and repair, so it is reported and not refused.
	GitFile          string
	BackLinkMismatch bool

	gitRoot, commonRoot, objRoot *os.Root
	closeAll                     func() error
}

// Open opens the repository whose git directory is gitDir, with no walk. If
// gitDir is a `.git` file it is followed once (to a directory: a gitfile that
// names a gitfile is ErrUnsupported). The work tree is Options.WorkTree, else
// core.worktree, else none.
//
// Errors satisfy errors.Is with ErrNotRepository, ErrUnsafe, ErrUnsupported,
// ErrConfined or packfile.ErrLimit.
func Open(gitDir string, o Options) (*Repository, error) {
	return open(gitDir, o, hostPlatform())
}

func open(gitDir string, o Options, plat platform) (*Repository, error) {
	return openWith(gitDir, o, plat, "")
}

// openWith is open for a Discover that found the git dir from a work tree:
// defWT, physical, is the work tree when neither o.WorkTree nor core.worktree
// names one, and it keeps the repository from being judged bare by its name.
func openWith(gitDir string, o Options, plat platform, defWT string) (r *Repository, err error) {
	if gitDir == "" {
		return nil, fail(ErrNotRepository, "", "empty path")
	}
	c := &opener{o: &o, lim: o.Limits.withDefaults(), plat: plat}
	if o.Confine != "" {
		// Confine is the caller's: resolved on disk, then the root of every
		// open.
		cabs, err2 := sys.abs(o.Confine)
		if err2 != nil {
			return nil, failWrap(ErrConfined, o.Confine, err2)
		}
		if c.baseDir, err = sys.eval(cabs); err != nil {
			return nil, failWrap(ErrConfined, o.Confine, err)
		}
		if c.base, err = sys.openBase(c.baseDir); err != nil {
			return nil, failWrap(ErrConfined, c.baseDir, err)
		}
	}
	defer func() {
		closeAllPins(c.pins)
		if err != nil {
			c.closeAll()
		}
	}()
	callerAbs, err := sys.abs(gitDir)
	if err != nil {
		return nil, failWrap(ErrNotRepository, gitDir, err)
	}
	abs, err := c.physical(callerAbs)
	if err != nil {
		return nil, err
	}

	if o.NoHops {
		if err = c.noSymlinkHop(callerAbs, abs); err != nil {
			return nil, err
		}
		// The text check above is advisory; this walk opens every component
		// on a handle and refuses a symlink as it is opened.
		if err = c.walkNoHops(callerAbs); err != nil {
			return nil, err
		}
	}

	// gitDir may be a gitfile (one hop).
	parent, name, fi, err := c.entry(abs)
	if err != nil {
		return nil, err
	}
	var gitfile string
	if fi.Mode().IsRegular() {
		if o.NoHops {
			// Whatever the walk saw: a gitfile may have been renamed over a
			// directory since, and following it would leave the walked set.
			return nil, fail(ErrUnsupported, abs, "a gitfile is not followed (NoHops)")
		}
		self := abs
		// Ownership is judged on the file that is read, once it is open.
		b, _, err2 := readSmallOwn(parent, name, self, c.lim.MaxSmallFile, func(f *os.File, fi fs.FileInfo) error {
			return ownershipCheck(c.plat, c.o, self, f, fi, c.o.WorkTree)
		}, nonblock.SwapRetries)
		if err2 != nil {
			return nil, err2
		}
		target, err2 := parseGitfile(b)
		if err2 != nil {
			return nil, failWrap(ErrNotRepository, abs, err2)
		}
		gitfile = abs
		if abs, err = c.follow(filepath.Dir(abs), target); err != nil {
			return nil, err
		}
		if _, _, fi, err = c.entry(abs); err != nil {
			return nil, err
		}
		if fi.Mode().IsRegular() {
			return nil, fail(ErrUnsupported, abs, "a gitfile names a gitfile")
		}
	}

	gitRoot, err := c.callerDir(abs)
	if err != nil {
		return nil, err
	}
	// Ownership comes before anything is read: git refuses even to parse the
	// config of a repository owned by someone else.
	if err = c.owned(abs, gitRoot); err != nil {
		return nil, err
	}
	head, err := headBytes(gitRoot, filepath.Join(abs, "HEAD"), c.lim.MaxSmallFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fail(ErrNotRepository, abs, "no HEAD")
		}
		return nil, err
	}
	if !validHEAD(head) {
		return nil, fail(ErrNotRepository, filepath.Join(abs, "HEAD"), "not a symbolic ref into refs/ or an object name")
	}

	r = &Repository{GitDir: abs, CommonDir: abs, gitRoot: gitRoot, commonRoot: gitRoot}

	// commondir: one hop.
	commonAbs := abs
	switch {
	case o.CommonDir != "":
		if commonAbs, err = c.trusted(o.CommonDir); err != nil {
			return nil, err
		}
	default:
		b, err2 := readSmall(gitRoot, "commondir", filepath.Join(abs, "commondir"), c.lim.MaxSmallFile)
		switch {
		case err2 == nil:
			if o.NoHops {
				return nil, fail(ErrUnsupported, filepath.Join(abs, "commondir"), "a commondir is not followed (NoHops)")
			}
			s, err3 := parseCommondir(b)
			if err3 != nil {
				return nil, failWrap(ErrNotRepository, filepath.Join(abs, "commondir"), err3)
			}
			if commonAbs, err = c.follow(abs, s); err != nil {
				return nil, err
			}
		case errors.Is(err2, fs.ErrNotExist):
		default:
			return nil, err2
		}
	}
	if commonAbs != abs {
		r.Linked = true
		r.CommonDir = commonAbs
		commonRoot, err2 := c.dir(commonAbs)
		if err2 != nil {
			return nil, err2
		}
		if err = c.owned(commonAbs, commonRoot); err != nil {
			return nil, err
		}
		chain, err2 := exists(commonRoot, "commondir", filepath.Join(commonAbs, "commondir"))
		if err2 != nil {
			return nil, err2
		}
		if chain {
			return nil, fail(ErrUnsupported, commonAbs, "a commondir names a directory with its own commondir")
		}
		r.commonRoot = commonRoot
	}
	if err = c.dirIn(r.commonRoot, r.CommonDir, "refs"); err != nil {
		return nil, err
	}
	r.ObjectsDir = filepath.Join(r.CommonDir, "objects")
	if o.ObjectsDir != "" {
		if r.ObjectsDir, err = c.trusted(o.ObjectsDir); err != nil {
			return nil, err
		}
		r.objRoot, err = c.dir(r.ObjectsDir)
	} else {
		// Opened once, from the common root that was validated, as a
		// directory: no second resolution of the path.
		r.objRoot, err = c.sub(r.commonRoot, "objects", r.ObjectsDir)
	}
	if err != nil {
		return nil, err
	}

	// Configuration and format.
	cfgPath := filepath.Join(r.CommonDir, "config")
	var cfg *gitconfig.Config
	// The fixed cost of a candidate is charged at its entry (opener.found).
	b, err := readSmall(r.commonRoot, "config", cfgPath, c.lim.MaxConfigBytes)
	if err == nil {
		err = c.charge(cfgPath, len(b))
	}
	switch {
	case err == nil:
		if cfg, err = parseConfig(b, cfgPath, c.lim); err != nil {
			return nil, inConfig(err)
		}
	case errors.Is(err, fs.ErrNotExist):
		cfg = &gitconfig.Config{}
		err = nil
	default:
		return nil, inConfig(err)
	}
	f, err := checkFormat(cfg, cfgPath)
	if err != nil {
		return nil, inConfig(err)
	}
	r.FormatVersion, r.Extensions = f.version, f.extensions
	var wtCfg *gitconfig.Config
	if wc, _, err2 := cfg.StrictBool("extensions.worktreeconfig"); err2 != nil {
		return nil, inConfig(failWrap(ErrUnsupported, cfgPath, err2))
	} else if wc {
		p := filepath.Join(abs, "config.worktree")
		wb, err2 := readSmall(gitRoot, "config.worktree", p, c.lim.MaxConfigBytes)
		if err2 == nil {
			err2 = c.charge(p, len(wb))
		}
		switch {
		case err2 == nil:
			if wtCfg, err = parseConfig(wb, p, c.lim); err != nil {
				return nil, inConfig(err)
			}
		case errors.Is(err2, fs.ErrNotExist):
		default:
			return nil, inConfig(err2)
		}
	}
	// core.bare and core.worktree: config.worktree first (git-worktree(1)).
	bare, bareSet, err := lookupBool("core.bare", wtCfg, cfg)
	if err != nil {
		return nil, inConfig(failWrap(ErrUnsupported, cfgPath, err))
	}
	switch {
	case r.Linked:
		r.Bare = false
	case bareSet:
		r.Bare = bare
	case defWT != "":
		r.Bare = false
	default:
		r.Bare = filepath.Base(abs) != ".git"
	}

	// The linked worktree's back-link.
	if r.Linked {
		if err = c.backLink(r, gitRoot); err != nil {
			return nil, err
		}
	}

	// Work tree.
	switch {
	case o.WorkTree != "":
		if r.WorkTree, err = c.trusted(o.WorkTree); err != nil {
			return nil, err
		}
	case r.Linked && gitfile != "":
		// opened through the work tree's own .git file: that directory.
		// (the directory of the path the caller gave, not of the physical
		// file: .git may be a symlink to a gitfile elsewhere)
		if r.WorkTree, err = c.physical(filepath.Dir(callerAbs)); err != nil {
			return nil, err
		}
	case !r.Linked && !r.Bare && o.CommonDir == "":
		if wt, ok := lookupString("core.worktree", wtCfg, cfg); ok {
			if r.WorkTree, err = c.follow(abs, wt); err != nil {
				return nil, err
			}
			r.WorkTreeFromConfig = true
		}
	}
	if r.WorkTree == "" && defWT != "" && !r.Linked && !r.Bare && o.CommonDir == "" {
		r.WorkTree = defWT
	}
	if r.WorkTree != "" {
		// A repository that has a work tree is not bare.
		r.Bare = false
		wroot, err2 := c.dir(r.WorkTree)
		if err2 != nil {
			return nil, err2
		}
		if err = c.owned(r.WorkTree, wroot); err != nil {
			return nil, err
		}
		if r.GitFile != "" {
			r.BackLinkMismatch = normPath(r.GitFile) != normPath(filepath.Join(r.WorkTree, ".git"))
		}
	}

	r.closeAll = c.closeAll
	return r, nil
}

// dirIn checks that name is a directory inside root (the refs directory of
// the common dir). It is only looked at, never opened, so a Stat is enough.
func (c *opener) dirIn(root *os.Root, base, name string) error {
	shown := filepath.Join(base, name)
	fi, err := sys.stat(root, name)
	if err != nil {
		return classify(err, shown)
	}
	if !fi.IsDir() {
		return fail(ErrNotRepository, shown, "not a directory (%v)", fi.Mode().Type())
	}
	return nil
}

// sub opens the directory name inside the opened root, as a directory
// ("name/."), tracked for closing.
func (c *opener) sub(root *os.Root, name, shown string) (*os.Root, error) {
	r, err := sys.openRoot(root, dotted(name))
	if err != nil {
		return nil, classify(err, shown)
	}
	c.roots = append(c.roots, r)
	return r, nil
}

// backLink reads GitDir/gitdir (git-worktree(1)): the `.git` file of the work
// tree, relative to GitDir when extensions.relativeWorktrees is on.
func (c *opener) backLink(r *Repository, gitRoot *os.Root) error {
	p := filepath.Join(r.GitDir, "gitdir")
	b, err := readSmall(gitRoot, "gitdir", p, c.lim.MaxSmallFile)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
	s, err := parseCommondir(b)
	if err != nil {
		return failWrap(ErrNotRepository, p, err)
	}
	// Only recorded, never opened: no confinement question arises, but a UNC
	// path is still not made absolute on Windows.
	if isWindows && windowsHostile(s) {
		return nil
	}
	if r.GitFile, err = c.resolve(r.GitDir, s); err != nil {
		return err
	}
	return nil
}

func lookupBool(name string, cfgs ...*gitconfig.Config) (v, set bool, err error) {
	for _, c := range cfgs {
		if c == nil {
			continue
		}
		if v, set, err = c.StrictBool(name); err != nil || set {
			return v, set, err
		}
	}
	return false, false, nil
}

func lookupString(name string, cfgs ...*gitconfig.Config) (string, bool) {
	for _, c := range cfgs {
		if c == nil {
			continue
		}
		if e, ok := c.Lookup(name); ok && e.HasValue {
			return e.Value, true
		}
	}
	return "", false
}

// Objects opens the object store on the objects directory handle that Open
// validated; the path is not resolved again. The store has its own handle, so
// it outlives Close of the Repository.
func (r *Repository) Objects(lim odb.Limits) (*odb.Store, error) {
	return r.ObjectsContext(context.Background(), lim)
}

// ObjectsContext is Objects with a context that bounds the loading of the pack
// indexes (odb.OpenRootContext).
func (r *Repository) ObjectsContext(ctx context.Context, lim odb.Limits) (*odb.Store, error) {
	if r.objRoot == nil {
		return nil, errors.New("repo: Objects on a closed Repository")
	}
	return odb.OpenRootContext(ctx, r.objRoot, lim)
}

// PackInfo is the stat of objects/pack, read through the objects directory
// handle: what changes when a pack is added or removed, for a caller that keeps
// an answer about the packs until it does.
func (r *Repository) PackInfo() (fs.FileInfo, error) {
	if r.objRoot == nil {
		return nil, errors.New("repo: PackInfo on a closed Repository")
	}
	return r.objRoot.Stat("pack")
}

// Close releases the directory handles. It is idempotent.
func (r *Repository) Close() error {
	if r.closeAll == nil {
		return nil
	}
	f := r.closeAll
	r.closeAll = nil
	r.gitRoot, r.commonRoot, r.objRoot = nil, nil, nil
	return f()
}

// Path is `git rev-parse --git-path name`: name is a slash-separated path
// relative to the repository (no ".."). HEAD, index, config.worktree, the root
// pseudo-refs, logs/HEAD, refs/bisect, refs/worktree and refs/rewritten lie
// under GitDir; everything else (refs, packed-refs, config, logs, worktrees,
// hooks, objects, ...) under CommonDir, with objects following ObjectsDir.
//
// A name with a ".." element would leave the repository: Path returns "" for
// it, and for a name with a NUL.
func (r *Repository) Path(name string) string {
	name = strings.Trim(filepath.ToSlash(name), "/")
	if strings.ContainsRune(name, 0) {
		return ""
	}
	for _, e := range strings.Split(name, "/") {
		if e == ".." {
			return ""
		}
	}
	if name == "objects" || strings.HasPrefix(name, "objects/") {
		return filepath.Join(r.ObjectsDir, filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(name, "objects"), "/")))
	}
	dir := r.CommonDir
	if perWorktree(name) {
		dir = r.GitDir
	}
	return filepath.Join(dir, filepath.FromSlash(name))
}

func hasDir(name, d string) bool { return name == d || strings.HasPrefix(name, d+"/") }

// perWorktree reports a name stored in the per-worktree git dir
// (git-worktree(1) « Details », gitrepository-layout(5)).
func perWorktree(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	switch first {
	case "refs":
		return hasDir(name, "refs/bisect") || hasDir(name, "refs/worktree") || hasDir(name, "refs/rewritten")
	case "logs":
		return name == "logs/HEAD" || hasDir(name, "logs/refs/bisect") ||
			hasDir(name, "logs/refs/worktree") || hasDir(name, "logs/refs/rewritten")
	case "info":
		return name == "info/sparse-checkout"
	case "branches", "common", "hooks", "lost-found", "modules", "remotes",
		"worktrees", "rr-cache", "svn", "config", "gc.pid", "packed-refs", "shallow":
		return false
	}
	return true
}
