package repo

// BarePolicy is safe.bareRepository: which bare repositories a walk accepts.
type BarePolicy int

const (
	// BareExplicit, the zero value and the safe default, refuses a bare
	// repository that discovery stumbled on; only an explicit path (Open,
	// Options.GitDir) reaches one.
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
}

const (
	defaultMaxSmallFile   = 8 << 10
	defaultMaxConfigBytes = 1 << 20
	maxPathBytes          = 64 << 10
)

func (l Limits) withDefaults() Limits {
	if l.MaxSmallFile <= 0 {
		l.MaxSmallFile = defaultMaxSmallFile
	}
	if l.MaxConfigBytes <= 0 {
		l.MaxConfigBytes = defaultMaxConfigBytes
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

	// Bare is safe.bareRepository. It is consulted by Discover only: Open
	// names its repository explicitly and always accepts a bare one.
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
	// leaves it fails with ErrConfined. A server sets it to its repositories
	// root. Unset, the root of the git dir's volume confines nothing but still
	// stops every resolution from following an absolute symlink, and a UNC or
	// device path found in a file is refused on Windows.
	Confine string

	Limits Limits
}
