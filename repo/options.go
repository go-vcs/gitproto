package repo

import "math"

// BarePolicy is safe.bareRepository: which bare repositories a walk accepts.
type BarePolicy int

const (
	// BareExplicit, the zero value and the safe default, is git's
	// safe.bareRepository=explicit: a walk refuses a directory that is itself
	// a git directory and is not an implicit bare repository by git's rule
	// (named `.git`, or inside `.git/worktrees/` or `.git/modules/`); only an explicit path (Open,
	// Options.GitDir) reaches one. A bare repository reached through a `.git`
	// gitfile or directory is accepted, as git accepts it.
	BareExplicit BarePolicy = iota
	// BareAll accepts any bare repository a walk finds (git 2.x behaviour).
	BareAll
)

// Limits bounds what Open reads; a zero field means the default.
type Limits struct {
	// MaxSmallFile bounds HEAD, a gitfile, commondir and a worktree gitdir
	// file. Default 8 KiB.
	MaxSmallFile int64
	// MaxConfigBytes bounds config and config.worktree. Default 1 MiB.
	MaxConfigBytes int64
	// MaxDiscoverConfigBytes bounds the config and config.worktree bytes read
	// across ONE Discover, all candidates together: a hostile tree of shaped
	// `.git` directories with large configs costs a bounded amount, however
	// deep the walk. Exceeding it is packfile.ErrLimit (fatal, fail closed).
	// Default max(8 MiB, 2*MaxConfigBytes+64 KiB): a config at the Open limit
	// is never refused by Discover alone. Every candidate opened also costs
	// 64 KiB; a value below 64 KiB is raised to 64 KiB.
	MaxDiscoverConfigBytes int64
	// MaxWalkDepth bounds the number of directories Discover climbs.
	// Default 4096.
	MaxWalkDepth int
}

const (
	defaultMaxSmallFile   = 8 << 10
	defaultMaxConfigBytes = 1 << 20
	defaultMaxWalkDepth   = 4096

	defaultMaxDiscoverConfigBytes = 8 << 20
	maxPathBytes                  = 64 << 10
)

func (l Limits) withDefaults() Limits {
	if l.MaxSmallFile <= 0 {
		l.MaxSmallFile = defaultMaxSmallFile
	}
	if l.MaxConfigBytes <= 0 {
		l.MaxConfigBytes = defaultMaxConfigBytes
	}
	if l.MaxDiscoverConfigBytes <= 0 {
		l.MaxDiscoverConfigBytes = defaultMaxDiscoverConfigBytes
		// One candidate may read config and config.worktree, each up to
		// MaxConfigBytes, so the default never sits below what Open accepts.
		// plus the fixed candidate cost.
		if l.MaxConfigBytes > (defaultMaxDiscoverConfigBytes-candidateCost)/2 {
			if l.MaxConfigBytes > (math.MaxInt64-candidateCost)/2 {
				l.MaxDiscoverConfigBytes = math.MaxInt64
			} else {
				l.MaxDiscoverConfigBytes = 2*l.MaxConfigBytes + candidateCost
			}
		}
	}
	// A budget below one candidate's fixed cost would refuse every Discover:
	// it is raised to candidateCost.
	if l.MaxDiscoverConfigBytes < candidateCost {
		l.MaxDiscoverConfigBytes = candidateCost
	}
	if l.MaxWalkDepth <= 0 {
		l.MaxWalkDepth = defaultMaxWalkDepth
	}
	return l
}

// Options configures Open (and Discover).
type Options struct {
	// Explicit overrides, the analogues of GIT_WORK_TREE, GIT_COMMON_DIR and
	// GIT_OBJECT_DIRECTORY. Empty means not set. WorkTree names the work tree
	// (core.worktree is then not consulted). CommonDir replaces a git dir's
	// commondir file and disables core.worktree (git-config(1)). ObjectsDir
	// replaces CommonDir/objects.
	WorkTree, CommonDir, ObjectsDir string

	// GitDir (GIT_DIR), when set, makes Discover skip the walk: it opens that
	// directory (or gitfile), ignoring ceilings and the file-system rule, and
	// start is only the default work tree. Open ignores it.
	GitDir string

	// Ceilings (GIT_CEILING_DIRECTORIES): absolute directories the walk does
	// not climb into; the start itself is never excluded. They are resolved
	// with EvalSymlinks unless CeilingsResolved (git's empty-entry shortcut,
	// see ParseCeilings). AcrossFilesystems (GIT_DISCOVERY_ACROSS_FILESYSTEM)
	// lets the walk climb into a directory on another device. Like git's, both
	// fail open (see Discover) and are not a security boundary: use Confine.
	Ceilings          []string
	CeilingsResolved  bool
	AcrossFilesystems bool

	// Bare is safe.bareRepository. It is consulted by Discover only: Open
	// names its repository explicitly and always accepts a bare one, and so
	// does Discover with GitDir set.
	Bare BarePolicy

	// Ownership (safe.directory, git-config(1)). The zero value checks every
	// directory against the effective user. SafeDirectories has the syntax of
	// the setting's value: "*" trusts everything, "<dir>" one directory,
	// "<dir>/*" every directory beneath <dir>; entries are absolute (no ~ or
	// %(prefix) expansion) and an empty entry is ignored. TrustedUIDs adds
	// owners (git's SUDO_UID, which is never read implicitly; ignored on
	// Windows, where owners are SIDs). SkipOwnership turns the check off.
	SafeDirectories []string
	TrustedUIDs     []uint32
	SkipOwnership   bool

	// Confine, when set, is a directory beneath which every path resolved
	// (git dir, common dir, work tree, objects, gitfile and commondir targets)
	// must lie, enforced by an os.Root opened on it: a symlink or ".." that
	// leaves it fails with ErrConfined. The paths the CALLER passes (Open's
	// argument, WorkTree, CommonDir, ObjectsDir, Confine itself) are trusted
	// and resolved on disk first, as git does, so /srv/git -> /data/git works;
	// what the repository CONTAINS (gitfile, commondir, core.worktree) is
	// untrusted: its target is resolved on disk too and must then lie inside
	// Confine.
	//
	// Confine must be the TENANT's directory, not a root shared by tenants:
	// a gitfile or commondir inside one tenant's repository can name a
	// sibling tenant's repository under a shared root, and ownership cannot
	// tell them apart when every tenant shares the service's uid. A server
	// that needs neither hop sets NoHops as well.
	//
	// Unset, nothing confines the paths and each directory is opened by its
	// resolved path, never through "/": ownership is still judged on the
	// opened handle.
	Confine string

	// NoHops refuses a gitfile and a commondir file (ErrUnsupported): the
	// repository must be the directory named, with its own objects. A bare
	// hosting server needs no hop. The path given to Open may not be, or lie
	// under, a symlink either (its resolved form must equal its cleaned
	// absolute form, apart from Confine itself): ErrUnsupported.
	//
	// NoHops covers the repository path only: ObjectsDir, CommonDir and
	// WorkTree are caller-supplied option paths, trusted as given, and may be
	// reached through a symlink.
	NoHops bool

	Limits Limits

	// cfgBudget is the config bytes one Discover may still read, shared by
	// every candidate it opens; nil outside Discover.
	cfgBudget *int64
}
