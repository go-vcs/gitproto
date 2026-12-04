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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-vcs/gitproto/internal/gitconfig"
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

func open(gitDir string, o Options, plat platform) (r *Repository, err error) {
	if gitDir == "" {
		return nil, fail(ErrNotRepository, "", "empty path")
	}
	abs, err := filepath.Abs(gitDir)
	if err != nil {
		return nil, failWrap(ErrNotRepository, gitDir, err)
	}
	c := &opener{o: &o, lim: o.Limits.withDefaults(), plat: plat}
	if o.Confine != "" {
		if c.baseDir, err = filepath.Abs(o.Confine); err != nil {
			return nil, failWrap(ErrConfined, o.Confine, err)
		}
	} else {
		c.baseDir = filepath.VolumeName(abs) + string(filepath.Separator)
	}
	if c.base, err = os.OpenRoot(c.baseDir); err != nil {
		return nil, failWrap(ErrNotRepository, c.baseDir, err)
	}
	defer func() {
		if err != nil {
			c.closeAll()
		}
	}()

	// gitDir may be a gitfile (one hop).
	fi, err := c.stat(abs)
	if err != nil {
		return nil, err
	}
	var gitfile string
	if fi.Mode().IsRegular() {
		if err = c.owned(abs, fi); err != nil {
			return nil, err
		}
		rel, err2 := c.rel(abs)
		if err2 != nil {
			return nil, err2
		}
		b, err2 := readSmall(c.base, rel, abs, c.lim.MaxSmallFile)
		if err2 != nil {
			return nil, err2
		}
		target, err2 := parseGitfile(b)
		if err2 != nil {
			return nil, failWrap(ErrNotRepository, abs, err2)
		}
		gitfile = abs
		if abs, err = c.resolve(filepath.Dir(abs), target); err != nil {
			return nil, err
		}
		if fi, err = c.stat(abs); err != nil {
			return nil, err
		}
		if fi.Mode().IsRegular() {
			return nil, fail(ErrUnsupported, abs, "a gitfile names a gitfile")
		}
	}
	_ = gitfile

	gitRoot, fi, err := c.dir(abs)
	if err != nil {
		return nil, err
	}
	// Ownership comes before anything is read: git refuses even to parse the
	// config of a repository owned by someone else.
	if err = c.owned(abs, fi); err != nil {
		return nil, err
	}
	head, err := readSmall(gitRoot, "HEAD", filepath.Join(abs, "HEAD"), c.lim.MaxSmallFile)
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
		if commonAbs, err = filepath.Abs(o.CommonDir); err != nil {
			return nil, failWrap(ErrNotRepository, o.CommonDir, err)
		}
	default:
		b, err2 := readSmall(gitRoot, "commondir", filepath.Join(abs, "commondir"), c.lim.MaxSmallFile)
		switch {
		case err2 == nil:
			s, err3 := parseCommondir(b)
			if err3 != nil {
				return nil, failWrap(ErrNotRepository, filepath.Join(abs, "commondir"), err3)
			}
			if commonAbs, err = c.resolve(abs, s); err != nil {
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
		commonRoot, cfi, err2 := c.dir(commonAbs)
		if err2 != nil {
			return nil, err2
		}
		if err = c.owned(commonAbs, cfi); err != nil {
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
	for _, d := range []string{"refs", "objects"} {
		if d == "objects" && o.ObjectsDir != "" {
			continue
		}
		if _, _, err = c.dirIn(r.commonRoot, r.CommonDir, d); err != nil {
			return nil, err
		}
	}
	r.ObjectsDir = filepath.Join(r.CommonDir, "objects")
	if o.ObjectsDir != "" {
		if r.ObjectsDir, err = filepath.Abs(o.ObjectsDir); err != nil {
			return nil, failWrap(ErrNotRepository, o.ObjectsDir, err)
		}
	}
	if r.objRoot, _, err = c.dir(r.ObjectsDir); err != nil {
		return nil, err
	}

	// Configuration and format.
	cfgPath := filepath.Join(r.CommonDir, "config")
	var cfg *gitconfig.Config
	b, err := readSmall(r.commonRoot, "config", cfgPath, c.lim.MaxConfigBytes)
	switch {
	case err == nil:
		if cfg, err = parseConfig(b, cfgPath, c.lim); err != nil {
			return nil, err
		}
	case errors.Is(err, fs.ErrNotExist):
		cfg = &gitconfig.Config{}
		err = nil
	default:
		return nil, err
	}
	f, err := checkFormat(cfg, cfgPath)
	if err != nil {
		return nil, err
	}
	r.FormatVersion, r.Extensions = f.version, f.extensions
	var wtCfg *gitconfig.Config
	if wc, _, err2 := cfg.StrictBool("extensions.worktreeconfig"); err2 != nil {
		return nil, failWrap(ErrUnsupported, cfgPath, err2)
	} else if wc {
		p := filepath.Join(abs, "config.worktree")
		wb, err2 := readSmall(gitRoot, "config.worktree", p, c.lim.MaxConfigBytes)
		switch {
		case err2 == nil:
			if wtCfg, err = parseConfig(wb, p, c.lim); err != nil {
				return nil, err
			}
		case errors.Is(err2, fs.ErrNotExist):
		default:
			return nil, err2
		}
	}
	// core.bare and core.worktree: config.worktree first (git-worktree(1)).
	bare, bareSet, err := lookupBool("core.bare", wtCfg, cfg)
	if err != nil {
		return nil, failWrap(ErrUnsupported, cfgPath, err)
	}
	switch {
	case r.Linked:
		r.Bare = false
	case bareSet:
		r.Bare = bare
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
		if r.WorkTree, err = filepath.Abs(o.WorkTree); err != nil {
			return nil, failWrap(ErrNotRepository, o.WorkTree, err)
		}
	case !r.Linked && !r.Bare && o.CommonDir == "":
		if wt, ok := lookupString("core.worktree", wtCfg, cfg); ok {
			if r.WorkTree, err = c.resolve(abs, wt); err != nil {
				return nil, err
			}
			r.WorkTreeFromConfig = true
		}
	}
	if r.WorkTree != "" {
		wfi, err2 := c.stat(r.WorkTree)
		if err2 != nil {
			return nil, err2
		}
		if !wfi.IsDir() {
			return nil, fail(ErrNotRepository, r.WorkTree, "the work tree is not a directory")
		}
		if err = c.owned(r.WorkTree, wfi); err != nil {
			return nil, err
		}
		if r.GitFile != "" {
			r.BackLinkMismatch = normPath(r.GitFile) != normPath(filepath.Join(r.WorkTree, ".git"))
		}
	}

	r.closeAll = c.closeAll
	return r, nil
}

// owned runs the ownership check; the work tree named by Options vouches for
// the git dirs the way a safe.directory entry for a work tree does.
func (c *opener) owned(path string, fi fs.FileInfo) error {
	return ownershipCheck(c.plat, c.o, path, fi, c.o.WorkTree)
}

// dirIn checks that name is a directory inside root (a refs or objects
// directory of the common dir) and returns its Stat.
func (c *opener) dirIn(root *os.Root, base, name string) (struct{}, fs.FileInfo, error) {
	shown := filepath.Join(base, name)
	fi, err := root.Stat(name)
	if err != nil {
		return struct{}{}, nil, classify(err, shown)
	}
	if !fi.IsDir() {
		return struct{}{}, nil, fail(ErrNotRepository, shown, "not a directory (%v)", fi.Mode().Type())
	}
	return struct{}{}, fi, nil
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
	if r.objRoot == nil {
		return nil, errors.New("repo: Objects on a closed Repository")
	}
	return odb.OpenRoot(r.objRoot, lim)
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
func (r *Repository) Path(name string) string {
	name = strings.Trim(filepath.ToSlash(name), "/")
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
