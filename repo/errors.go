package repo

import (
	"errors"
	"fmt"
)

// The error kinds. Every error this package returns satisfies errors.Is with
// exactly one of them (or with packfile.ErrLimit for a file over its bound).
// The concrete errors carry paths for the operator's log: they must not be
// shown to a remote client, as odb says of its own errors.
var (
	// ErrNotFound: a walk ended without a repository (returned by Discover).
	ErrNotFound = errors.New("repo: no git repository found")
	// ErrNotRepository: an explicit git dir, a gitfile or a commondir names
	// something that is not a valid git directory, or a file that must be
	// regular is a FIFO, a device or a socket.
	ErrNotRepository = errors.New("repo: not a git repository")
	// ErrUnsafe: the ownership check (safe.directory) refused a path.
	ErrUnsafe = errors.New("repo: unsafe repository ownership")
	// ErrBare: a bare repository found by a walk under BareExplicit (returned
	// by Discover).
	ErrBare = errors.New("repo: bare repository refused")
	// ErrUnsupported: a repository format this package does not implement
	// (version above 1, an unknown extension, sha256, reftable, includes in
	// the repository config, a gitfile or commondir chain).
	ErrUnsupported = errors.New("repo: unsupported repository")
	// ErrConfined: a path resolved outside Options.Confine.
	ErrConfined = errors.New("repo: path outside the confinement")
)

// Error is the concrete error of this package.
type Error struct {
	Kind error  // one of the Err values above, or packfile.ErrLimit
	Path string // the path concerned, for logs only
	Msg  string
	Err  error // the underlying error, if any
	// Config is true when the error comes from reading or judging the
	// repository's config or config.worktree (size, parse, format, extension),
	// whatever the file is named: a caller that tells "git can serve this
	// repository" from "this is not one" reads it instead of a path's base name.
	Config bool
}

// inConfig marks err, when it is an *Error, as coming from the config step.
func inConfig(err error) error {
	var e *Error
	if errors.As(err, &e) {
		e.Config = true
	}
	return err
}

func (e *Error) Error() string {
	s := e.Kind.Error()
	if e.Path != "" {
		s += ": " + e.Path
	}
	if e.Msg != "" {
		s += ": " + e.Msg
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Is reports the kind.
func (e *Error) Is(target error) bool { return target == e.Kind }

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.Err }

func fail(kind error, path, format string, a ...any) error {
	return &Error{Kind: kind, Path: path, Msg: fmt.Sprintf(format, a...)}
}

func failWrap(kind error, path string, err error) error {
	return &Error{Kind: kind, Path: path, Err: err}
}

// The reasons a walk ended without a repository (NotFoundError.Reason).
const (
	ReasonRoot               = "root"
	ReasonCeiling            = "ceiling"
	ReasonFilesystemBoundary = "filesystem boundary"
	ReasonDepthLimit         = "depth limit"
)

// NotFoundError is the ErrNotFound error: the walk from Start stopped at
// StoppedAt, a directory it looked into, for Reason.
type NotFoundError struct {
	Start, StoppedAt, Reason string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("%s: from %s, stopped at %s (%s)", ErrNotFound.Error(), e.Start, e.StoppedAt, e.Reason)
}

// Is reports ErrNotFound.
func (e *NotFoundError) Is(target error) bool { return target == ErrNotFound }

// UnsafeError is the ErrUnsafe error: Path is owned by Owner (a uid, or a SID on
// Windows) and the trusted identities were Want.
type UnsafeError struct {
	Path  string
	Owner string
	Want  string
	Err   error // why the owner could not be read, if that is the reason
}

func (e *UnsafeError) Error() string {
	s := fmt.Sprintf("repo: unsafe repository ownership: %s is owned by %s, trusted: %s", e.Path, e.Owner, e.Want)
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Is reports ErrUnsafe.
func (e *UnsafeError) Is(target error) bool { return target == ErrUnsafe }

// Unwrap returns the reason the owner could not be read, if any.
func (e *UnsafeError) Unwrap() error { return e.Err }
