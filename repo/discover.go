package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-vcs/gitproto/packfile"
)

// Discover finds the repository containing start, as git does from its working
// directory: at each directory, from start upwards, a `.git` directory or file
// is tried and then the directory itself as a git dir (a bare repository), and
// the walk stops at a ceiling, at a file-system boundary, at the root or after
// Limits.MaxWalkDepth directories. Every candidate is validated by the same
// code as Open.
//
// With Options.GitDir set there is no walk: that directory is opened, ceilings
// and the file-system rule do not apply, a bare repository is accepted, and
// start (when not empty) is only the default work tree.
//
// A `.git` directory that is not a git directory is skipped, as git skips it; a
// `.git` file whose target is not a git directory, and a `.git` that is a FIFO,
// a socket or a device, are errors (ErrNotRepository), never a reason to climb.
// Options.Bare is git's safe.bareRepository. Under BareExplicit the walk
// refuses (ErrBare) only a directory that is itself a git directory and is not
// named `.git`, exactly as `safe.bareRepository=explicit` does; a `.git`
// gitfile pointing to a bare repository, a `.git` directory with core.bare=true
// and a bare repository named `.git` are accepted. The decision is by position
// only: the candidate's own config, commondir and core.worktree cannot change
// it. A walk that ends without a repository is a *NotFoundError.
//
// A shaped `.git` directory that Open then rejects as not a repository (a
// missing core.worktree, say) is skipped and the walk goes on upward, so the
// parent's repository is returned where git would stop; every other failure is
// fatal. The config bytes read by all candidates of one Discover are bounded by
// Limits.MaxDiscoverConfigBytes (ErrLimit).
//
// Ceilings and the file-system rule are an optimisation that fail open, as
// git's do, never a security boundary: a missing ceiling, a relative entry, a
// case difference (case-insensitive file systems), a symlink swapped after the
// check, a symlinked entry with CeilingsResolved set (or the entries after an
// empty one in ParseCeilings), and a ceiling equal to start (the start is never
// excluded) all let the walk climb. A server that must stay inside a tree sets
// Options.Confine, which is enforced on every path resolved.
//
// Probing is by metadata only (lstat, stat): nothing is opened or read until
// a candidate has the shape of a git directory, so no FIFO blocks the walk. A
// file system that itself hangs (a dead network mount in an ancestor) hangs
// the stat, as it does git's.
func Discover(start string, o Options) (*Repository, error) {
	return discover(start, o, hostPlatform())
}

func discover(start string, o Options, plat platform) (*Repository, error) {
	budget := o.Limits.withDefaults().MaxDiscoverConfigBytes
	o.cfgBudget = &budget
	c := &opener{o: &o, lim: o.Limits.withDefaults(), plat: plat}
	if o.Confine != "" {
		cabs, err := sys.abs(o.Confine)
		if err != nil {
			return nil, failWrap(ErrConfined, o.Confine, err)
		}
		if c.baseDir, err = sys.eval(cabs); err != nil {
			return nil, failWrap(ErrConfined, o.Confine, err)
		}
	}
	var real string
	if start != "" {
		abs, err := sys.abs(start)
		if err != nil {
			return nil, failWrap(ErrNotRepository, start, err)
		}
		if real, err = c.physical(abs); err != nil {
			return nil, err
		}
		if o.NoHops {
			if err = c.noSymlinkHop(abs, real); err != nil {
				return nil, err
			}
		}
		fi, err := sys.statPath(real)
		if err != nil {
			return nil, failWrap(ErrNotRepository, real, err)
		}
		if !fi.IsDir() {
			return nil, fail(ErrNotRepository, real, "start is not a directory")
		}
	}
	if o.GitDir != "" {
		return openWith(o.GitDir, o, plat, real)
	}
	switch start {
	case "":
		return nil, fail(ErrNotRepository, "", "empty path")
	}

	ceilings := c.ceilings()
	for d, depth := real, 1; ; depth++ {
		r, err := c.try(d)
		if err != nil || r != nil {
			return r, err
		}
		parent := filepath.Dir(d)
		stop := func(reason string) error {
			return &NotFoundError{Start: real, StoppedAt: d, Reason: reason}
		}
		switch {
		case parent == d:
			return nil, stop(ReasonRoot)
		case c.baseDir != "" && normPath(d) == normPath(c.baseDir):
			// Confine is the top of what may be looked at.
			return nil, stop(ReasonCeiling)
		case isCeiling(ceilings, parent):
			return nil, stop(ReasonCeiling)
		case depth >= c.lim.MaxWalkDepth:
			return nil, stop(ReasonDepthLimit)
		}
		if !o.AcrossFilesystems {
			dd, ok, err := sys.devOf(d)
			if err != nil {
				return nil, failWrap(ErrNotRepository, d, err)
			}
			if ok {
				pd, _, err := sys.devOf(parent)
				if err != nil {
					return nil, failWrap(ErrNotRepository, parent, err)
				}
				if pd != dd {
					return nil, stop(ReasonFilesystemBoundary)
				}
			}
		}
		d = parent
	}
}

// ceilingAbs keeps an absolute ceiling entry and drops a relative or empty
// one. On Windows a rooted entry without a drive ("/x", `\x`) is anchored to
// the current drive, as git does, and the device namespace and incomplete UNC
// paths are dropped, with the rules of a safe.directory entry (absEntry).
func ceilingAbs(e string) (string, bool) {
	a, ok := absEntry(filepath.ToSlash(e))
	if !ok {
		return "", false
	}
	return filepath.FromSlash(a), true
}

// ceilings is the list the walk stops below, cleaned and, unless
// Options.CeilingsResolved, resolved on disk. A relative entry is ignored, and
// so is an entry that cannot be resolved, as git ignores it.
func (c *opener) ceilings() []string {
	var out []string
	for _, e := range c.o.Ceilings {
		e, ok := ceilingAbs(e)
		if !ok {
			continue
		}
		e = filepath.Clean(e)
		if !c.o.CeilingsResolved {
			r, err := sys.eval(e)
			if err != nil {
				continue
			}
			e = r
		}
		out = append(out, normPath(e))
	}
	return out
}

func isCeiling(ceilings []string, p string) bool {
	n := normPath(p)
	for _, c := range ceilings {
		if c == n {
			return true
		}
	}
	return false
}

// try looks for a repository at d: d/.git first, then d itself.
func (c *opener) try(d string) (*Repository, error) {
	gp := filepath.Join(d, ".git")
	if fi, err := sys.lstatPath(gp); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 {
			// git follows it; a dangling link is as good as no `.git`.
			fi, err = sys.statPath(gp)
		}
		if err == nil {
			switch {
			case fi.Mode().IsRegular():
				// A gitfile: git dies on one it cannot follow.
				r, err := c.found(gp, d, false)
				return r, err
			case fi.IsDir():
				// git tests the shape (is_git_directory) before the owner: a
				// `.git` that is not a git directory is skipped whoever owns
				// it, and only a valid one can be ErrUnsafe.
				if c.looksLikeGitDir(gp) {
					r, err := c.found(gp, d, false)
					if err == nil || !errors.Is(err, ErrNotRepository) {
						return r, err
					}
				}
				// Not a git directory: git goes on upward.
			default:
				return nil, fail(ErrNotRepository, gp, "not a file or directory (%v)", fi.Mode().Type())
			}
		}
	}
	if !c.looksLikeGitDir(d) {
		return nil, nil
	}
	r, err := c.found(d, "", true)
	if err != nil {
		if errors.Is(err, ErrNotRepository) {
			return nil, nil
		}
		return nil, err
	}
	r.InsideGitDir = true
	return r, nil
}

// candidateCost is charged to the Discover budget for every candidate that
// is opened (charged at entry), so a tree of shaped `.git` directories with tiny
// configs is bounded (default budget 8 MiB: 128 candidates).
const candidateCost = 64 << 10

// charge takes n config bytes from the Discover-wide budget (a no-op for
// Open); an empty budget is packfile.ErrLimit.
func (c *opener) charge(path string, n int) error {
	b := c.o.cfgBudget
	if b == nil {
		return nil
	}
	*b -= int64(n)
	if *b < 0 {
		return &Error{Kind: packfile.ErrLimit, Path: path, Msg: "config bytes read by one Discover exceed Limits.MaxDiscoverConfigBytes"}
	}
	return nil
}

// isImplicitBareRepo ports is_implicit_bare_repo (setup.c): the path ends with
// a `.git` component, or lies inside the git directory of a secondary worktree
// (`/.git/worktrees/`) or of a non-embedded submodule (`/.git/modules/`). Git
// compares with '/' separators (Windows paths are normalised first).
func isImplicitBareRepo(path string) bool {
	p := filepath.ToSlash(path)
	if p == ".git" || strings.HasSuffix(p, "/.git") {
		return true
	}
	return strings.Contains(p, "/.git/worktrees/") || strings.Contains(p, "/.git/modules/")
}

// found opens gitDir (through Open's validation) with wt as the default work
// tree, and applies the bare policy. implicit is true when the walk found the
// directory itself to be a git directory (not through a `.git` entry in it).
func (c *opener) found(gitDir, wt string, implicit bool) (*Repository, error) {
	// Every candidate on which the walk opens anything beyond the stat costs a
	// fixed amount of the budget, charged at entry, whatever rejects it later.
	if err := c.charge(gitDir, candidateCost); err != nil {
		return nil, err
	}
	r, err := openWith(gitDir, *c.o, c.plat, wt)
	if err != nil {
		return nil, err
	}
	if implicit && c.o.Bare != BareAll && !isImplicitBareRepo(r.GitDir) {
		// safe.bareRepository=explicit (setup.c): git refuses only a directory
		// that is itself a git directory and is not an implicit bare repo
		// (see isImplicitBareRepo). A gitfile target, a `.git` directory with
		// core.bare=true and a bare repository named `.git` are all accepted.
		err := fail(ErrBare, r.GitDir, "a bare repository found by the walk (Options.Bare is BareExplicit)")
		r.Close()
		return nil, err
	}
	return r, nil
}

// looksLikeGitDir is the cheap shape test that keeps the walk from opening and
// ownership-checking every ancestor: HEAD, and either a commondir or the
// objects and refs directories.
func (c *opener) looksLikeGitDir(d string) bool {
	if _, err := sys.statPath(filepath.Join(d, "HEAD")); err != nil {
		if _, err2 := sys.lstatPath(filepath.Join(d, "HEAD")); err2 != nil {
			return false
		}
	}
	if _, err := sys.lstatPath(filepath.Join(d, "commondir")); err == nil {
		return true
	}
	for _, n := range []string{"objects", "refs"} {
		fi, err := sys.statPath(filepath.Join(d, n))
		if err != nil || !fi.IsDir() {
			return false
		}
	}
	return true
}

// ParseCeilings parses the value of GIT_CEILING_DIRECTORIES: entries separated
// by os.PathListSeparator, relative entries ignored. An empty entry makes the
// entries after it be kept as they are, without symlink resolution (git's
// documented shortcut for a ceiling on a slow or absent mount); the entries
// before it are resolved here, and one that cannot be is dropped. resolved
// reports that an empty entry was found: pass it as Options.CeilingsResolved.
// The entries kept as they are (after an empty one, e.g. "link::link": the
// second stays unresolved) are compared textually with the resolved walk and
// fail open when they name a symlink; see Discover.
func ParseCeilings(s string) (dirs []string, resolved bool) {
	if s == "" {
		return nil, false
	}
	parts := strings.Split(s, string(os.PathListSeparator))
	empty := -1
	for i, e := range parts {
		if e == "" {
			empty = i
			break
		}
	}
	for i, e := range parts {
		e, ok := ceilingAbs(e)
		if !ok {
			continue
		}
		e = filepath.Clean(e)
		if empty >= 0 && i < empty {
			// Before the empty entry: resolved now, dropped when it cannot be.
			r, err := sys.eval(e)
			if err != nil {
				continue
			}
			e = r
		}
		dirs = append(dirs, e)
	}
	return dirs, empty >= 0
}

// OptionsFromEnv maps the GIT_* variables onto Options: GIT_DIR, GIT_WORK_TREE,
// GIT_COMMON_DIR, GIT_OBJECT_DIRECTORY, GIT_CEILING_DIRECTORIES and
// GIT_DISCOVERY_ACROSS_FILESYSTEM. lookup is os.LookupEnv in a command; this
// package never reads the environment itself. An empty variable is unset.
// GIT_ALTERNATE_OBJECT_DIRECTORIES set is ErrUnsupported (odb refuses
// alternates), and so is a GIT_DISCOVERY_ACROSS_FILESYSTEM that is not a boolean.
func OptionsFromEnv(lookup func(string) (string, bool)) (Options, error) {
	var o Options
	get := func(k string) string {
		v, _ := lookup(k)
		return v
	}
	if get("GIT_ALTERNATE_OBJECT_DIRECTORIES") != "" {
		return Options{}, fail(ErrUnsupported, "", "GIT_ALTERNATE_OBJECT_DIRECTORIES is set: alternates are not supported")
	}
	o.GitDir = get("GIT_DIR")
	o.WorkTree = get("GIT_WORK_TREE")
	o.CommonDir = get("GIT_COMMON_DIR")
	o.ObjectsDir = get("GIT_OBJECT_DIRECTORY")
	o.Ceilings, o.CeilingsResolved = ParseCeilings(get("GIT_CEILING_DIRECTORIES"))
	if v := get("GIT_DISCOVERY_ACROSS_FILESYSTEM"); v != "" {
		b, ok := parseGitBool(v)
		if !ok {
			return Options{}, fail(ErrUnsupported, "", "GIT_DISCOVERY_ACROSS_FILESYSTEM=%q is not a boolean", v)
		}
		o.AcrossFilesystems = b
	}
	return o, nil
}

// parseGitBool is git's boolean: true/yes/on or a non-zero integer, false/no/off
// or zero.
func parseGitBool(s string) (v, ok bool) {
	switch strings.ToLower(s) {
	case "true", "yes", "on":
		return true, true
	case "false", "no", "off":
		return false, true
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return false, false
	}
	return n != 0, true
}
