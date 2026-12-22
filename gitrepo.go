package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-vcs/gitproto/internal/alternates"
	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// GitRepo is a Repository backed by the git binary on an on-disk repository.
//
// Milestone 1 delegates object reading and pack building to git: every
// command line is fixed in this file, nothing from the wire reaches argv
// (object ids are validated 40-hex strings written to stdin), no shell is
// involved, and git runs with a minimal environment and no user or system
// configuration.
type GitRepo struct {
	// Dir is the repository's git directory (a bare repository, or a
	// .git directory).
	Dir string
	// Git is the git executable. Empty means "git" found on PATH.
	Git string
	// PackThreads is passed to git pack-objects as --threads. Zero leaves
	// git's default (all cores).
	PackThreads int
	// NoNativeRefs makes Refs always ask git, never read the ref files.
	NoNativeRefs bool
	// NoNativeObjects makes the peel of tags (Refs) and CommonCommits always ask
	// git cat-file, never read the object store (peel.go). Without it they read
	// the objects in Go and ask git only when the store cannot answer: alternates,
	// a non-SHA-1 format, an oversized or corrupt tag.
	NoNativeObjects bool
	// Repo is the opened repository the ref files are read through (HEAD and
	// per-worktree refs from its GitDir, shared refs and packed-refs from its
	// CommonDir, all on the handles Open validated). Nil means Refs opens Dir
	// for each call; a caller that serves many requests opens it once
	// (NewGitRepo) and keeps it open.
	Repo *repo.Repository
	// GitTimeout bounds every short git process this type starts to list or
	// resolve refs (the fallback listing, the peel of a loose ref, rev-parse,
	// cat-file): such a process can wait forever on a FIFO swapped in for HEAD
	// or planted at objects/info/alternates. On the deadline the whole process
	// group is killed (unix). It bounds the native object reads (peel.go) of one
	// call the same way, so one setting bounds both paths. Zero means
	// DefaultGitTimeout. A NEGATIVE value means NO bound, by design: only an
	// operator's own setting reaches it. pack-objects is not bounded by it.
	GitTimeout time.Duration
	// NoNativePack makes WritePack always run git pack-objects. Without it
	// WritePack writes the pack in Go (nativepack.go) and runs git only when the
	// native writer declines, before its first byte: see nativepack.go for the
	// cases. NoNativeObjects implies it. PackThreads only feeds git.
	NoNativePack bool
	// NoCommitGraph keeps the native pack writer from reading the repository's
	// commit-graph (objects/info/commit-graph*), so it reads every commit from the
	// object store. The graph is otherwise used when it passes every check of
	// internal/commitgraph, and ignored when the repository has replace refs.
	NoCommitGraph bool
	// MaxPackWriters bounds the native pack writers that run at once on this
	// GitRepo; a request waits for a slot only as long as its context lives. Zero
	// means GOMAXPROCS. It is read on the first WritePack.
	MaxPackWriters int

	native    *nativeStore  // the shared object store, opened on first use (peel.go)
	packSlots chan struct{} // the semaphore of native pack writers (nativepack.go)
}

// Close releases the object store the native reads keep open between calls
// (peel.go). Calls after Close are answered by git. A GitRepo that is never
// closed holds one store until the process ends.
func (g *GitRepo) Close() error { return g.nativeStore().close() }

// DefaultGitTimeout is GitRepo.GitTimeout when it is zero.
const DefaultGitTimeout = 30 * time.Second

// ConfigBeyondReader reports whether err, from repo.Open, is the config being
// over its bound or not one the reader parses: a repository git serves, so the
// caller falls back to a GitRepo without an opened Repository (git, bounded by
// GitTimeout) instead of refusing it. A FIFO, an ownership refusal or any other
// failure is not one.
func ConfigBeyondReader(err error) bool {
	var e *repo.Error
	// The step that failed is named by repo (Error.Config), not guessed from
	// the path: a gitfile or a directory called "config" is not the config.
	return errors.As(err, &e) && e.Config &&
		(errors.Is(err, packfile.ErrLimit) || errors.Is(err, repo.ErrUnsupported))
}

// NewGitRepo is a GitRepo on an opened repository; the caller keeps r open
// while the GitRepo is used and closes it.
func NewGitRepo(r *repo.Repository) *GitRepo {
	return &GitRepo{Dir: r.GitDir, Repo: r}
}

// cmd builds a git command, or refuses: no git process is prepared for a
// repository whose configuration names a promisor remote, a partial clone or a
// remote helper (see checkConfig), whatever the git's version.
func (g *GitRepo) cmd(ctx context.Context, args ...string) (*exec.Cmd, error) {
	if err := g.checkConfig(); err != nil {
		return nil, err
	}
	bin := g.Git
	if bin == "" {
		bin = "git"
	}
	c := exec.CommandContext(ctx, bin, args...)
	env := []string{
		"GIT_DIR=" + g.Dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		// Defence in depth only; the primary layer is checkConfig, which refuses
		// a repository whose config names a promisor remote, a partial clone or a
		// remote helper before git starts, on any git version.
		// GIT_NO_LAZY_FETCH is read by git 2.45 and later only.
		"GIT_NO_LAZY_FETCH=1",
		// GIT_ALLOW_PROTOCOL restricts the "<scheme>::" URL route only. It does
		// NOT cover a helper named by remote.<name>.vcs: git takes that name
		// verbatim from the config and the allow list is an exact match on a
		// transport name. "-" is used rather than "none" (a helper named none
		// would be allowed) or "" (one empty name, which "::x" selects).
		"GIT_ALLOW_PROTOCOL=" + allowNoTransport,
		"LC_ALL=C",
	}
	for _, k := range []string{"PATH", "SYSTEMROOT", "TMPDIR", "TEMP", "TMP"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if g.Repo != nil && g.Repo.ObjectsDir != "" {
		// Git reads the directory the alternates check walked, not its own guess.
		env = append(env, "GIT_OBJECT_DIRECTORY="+g.Repo.ObjectsDir)
	}
	c.Env = env
	ownProcessGroup(c)
	return c, nil
}

// bound returns ctx under GitTimeout: the one operator setting that bounds the
// git processes and the native object reads alike. A negative GitTimeout means
// no bound (the cancel func is then a no-op).
func (g *GitRepo) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if g.GitTimeout < 0 {
		return ctx, func() {}
	}
	d := g.GitTimeout
	if d == 0 {
		d = DefaultGitTimeout
	}
	return context.WithTimeout(ctx, d)
}

// run executes a git command with stdin and returns stdout; a non-zero exit
// is an *exec.ExitError carrying a bounded stderr. The process runs under
// GitTimeout (the resource is bounded here, so no caller can forget it).
func (g *GitRepo) run(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	ctx, cancel := g.bound(ctx)
	defer cancel()
	c, err := g.cmd(ctx, args...)
	if err != nil {
		return nil, err
	}
	// Only these short calls give up on pipes a surviving child holds. WritePack
	// has none: Wait there returns only after every byte reached its writer, so
	// no write to w happens after WritePack returns.
	c.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	errb := &boundedBuffer{max: 4096}
	c.Stdout, c.Stderr = &out, errb
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	if err := c.Run(); err != nil {
		return out.Bytes(), &gitError{args: args, err: err, stderr: errb.String()}
	}
	return out.Bytes(), nil
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (e *gitError) Error() string {
	return fmt.Sprintf("gitproto: git %s: %v: %s", e.args[0], e.err, strings.TrimSpace(e.stderr))
}
func (e *gitError) Unwrap() error { return e.err }

type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
func (b *boundedBuffer) String() string { return b.buf.String() }

// cancelWriter forwards to w; when w fails, the consumer is gone: it records
// the error and cancels the context so git is killed instead of awaited.
type cancelWriter struct {
	w      io.Writer
	cancel context.CancelFunc
	err    error
}

func (c *cancelWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if err != nil {
		c.err = err
		c.cancel()
	}
	return n, err
}

// exitCode returns the exit status of a failed git command, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// Refs implements Repository. A repository using the files ref backend is
// read directly (refs_files.go); anything that reader does not fully
// understand, reftable included, is answered by git.
func (g *GitRepo) Refs(ctx context.Context) ([]Ref, error) {
	return g.refs(ctx, true)
}

// RefsUnpeeled is Refs without the peeling that costs a process: a loose ref
// outside refs/heads/ may lack its Peeled id. Every ID is exact, so it answers
// "is this object a ref's tip" without spawning git; serveFetch asks it first
// and falls back to Refs only for a want that is not a tip.
func (g *GitRepo) RefsUnpeeled(ctx context.Context) ([]Ref, error) {
	return g.refs(ctx, false)
}

func (g *GitRepo) refs(ctx context.Context, peel bool) ([]Ref, error) {
	if !g.NoNativeRefs {
		refs, err := g.refsNative(ctx, peel)
		if err == nil || !errors.Is(err, errUnsupported) {
			return refs, err
		}
	}
	return g.refsViaGit(ctx)
}

// refsViaGit lists refs with git for-each-ref and friends.
func (g *GitRepo) refsViaGit(ctx context.Context) ([]Ref, error) {
	// A process spawn costs more than everything this package does in Go
	// (profiled: 2% of the wall time is on-CPU in this process), so the
	// listing spends as few as it can: for-each-ref and symbolic-ref run
	// at the same time, and the peel and HEAD questions below usually need
	// no process at all.
	type result struct {
		out []byte
		err error
	}
	headc := make(chan result, 1)
	go func() {
		out, err := g.run(ctx, "", "symbolic-ref", "-q", "HEAD")
		headc <- result{out, err}
	}()
	out, err := g.run(ctx, "", "for-each-ref",
		"--format=%(objectname)%00%(refname)%00%(*objectname)%00%(symref)%00%(*objecttype)")
	headRes := <-headc // always drained: the goroutine never outlives the call
	if err != nil {
		return nil, err
	}
	var refs []Ref
	var peel []int
	byName := map[string]int{}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\x00")
		n := len(f)
		f = append(f, "", "", "", "", "") // indexing below never depends on the count check
		if n != 5 || !ValidOID(f[0]) {
			return nil, fmt.Errorf("gitproto: unexpected for-each-ref line %q", line)
		}
		r := Ref{ID: f[0], Name: f[1], Target: f[3]}
		if f[2] != "" {
			r.Peeled = f[2]
		}
		byName[r.Name] = len(refs)
		// for-each-ref's %(*objectname) peels one level, which is the whole
		// peel unless that object is itself a tag (a tag of a tag): only
		// those need git cat-file, in one process for all of them.
		if f[2] != "" && f[4] == "tag" {
			peel = append(peel, len(refs))
		}
		refs = append(refs, r)
	}
	store := &storeHolder{g: g, r: g.Repo}
	if len(peel) > 0 {
		ids := make([]string, len(peel))
		for k, i := range peel {
			ids[k] = refs[i].ID
		}
		lines, err := g.peelBatch(ctx, store, ids)
		if err != nil {
			return nil, err
		}
		for k, i := range peel {
			switch {
			case ValidOID(lines[k]):
				refs[i].Peeled = lines[k]
			case strings.HasSuffix(lines[k], " missing"):
				// no longer resolves: keep for-each-ref's one-level answer
			default:
				return nil, fmt.Errorf("gitproto: unexpected cat-file line %q", lines[k])
			}
		}
	}

	head := Ref{Name: "HEAD"}
	if headRes.err == nil {
		head.Target = strings.TrimSpace(string(headRes.out))
	} else if exitCode(headRes.err) != 1 { // 1: HEAD is detached
		return nil, headRes.err
	}
	if i, ok := byName[head.Target]; ok && head.Target != "" {
		// HEAD names a ref the listing already resolved and peeled.
		head.ID, head.Peeled = refs[i].ID, refs[i].Peeled
		return slices.Insert(refs, 0, head), nil
	}
	id, ok, err := g.revParse(ctx, "HEAD")
	if err != nil {
		return nil, err
	}
	switch {
	case ok:
		head.ID = id
		p, found, err := g.peelHead(ctx, store, id)
		if err != nil {
			return nil, err
		}
		if found && p != id {
			head.Peeled = p
		}
		refs = slices.Insert(refs, 0, head)
	case head.Target != "":
		refs = slices.Insert(refs, 0, head) // unborn
	}
	return refs, nil
}

// revParse resolves a fixed rev expression to an object id; ok is false when
// it does not resolve.
func (g *GitRepo) revParse(ctx context.Context, spec string) (id string, ok bool, err error) {
	out, err := g.run(ctx, "", "rev-parse", "-q", "--verify", spec)
	if err != nil {
		if exitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	id = strings.TrimSpace(string(out))
	if !ValidOID(id) {
		return "", false, fmt.Errorf("gitproto: rev-parse returned %q", id)
	}
	return id, true, nil
}

// peelHead is `rev-parse HEAD^{}` of a HEAD that resolved to id: the object
// store answers when it can, else git does. ok is false when it does not
// resolve (a missing object).
func (g *GitRepo) peelHead(ctx context.Context, h *storeHolder, id string) (string, bool, error) {
	var p string
	var found bool
	done, err := g.nativeRun(ctx, h, func(c context.Context, s objectStore) bool {
		var perr error
		p, found, perr = peelTag(c, s, id)
		return perr == nil
	})
	if err != nil {
		return "", false, err
	}
	if done {
		return p, found, nil
	}
	return g.revParse(ctx, "HEAD^{}")
}

// CommonCommits implements Repository. The object store answers when it can
// (the id exists and is a commit); git cat-file --batch-check answers when it
// cannot.
func (g *GitRepo) CommonCommits(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, id := range ids {
		if !ValidOID(id) {
			return nil, fmt.Errorf("gitproto: invalid object id %q", id)
		}
		in.WriteString(id + "\n")
	}
	h := &storeHolder{g: g, r: g.Repo}
	var common []string
	done, err := g.nativeRun(ctx, h, func(c context.Context, s objectStore) bool {
		var ok bool
		common, ok = commitsNative(c, s, ids)
		return ok
	})
	if err != nil {
		return nil, err
	}
	if done {
		return common, nil
	}
	out, err := g.run(ctx, in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		if id, ok := strings.CutSuffix(line, " commit"); ok && ValidOID(id) {
			common = append(common, id)
		}
	}
	return common, nil
}

// Bounds of the alternates chain walk, after git's own: add_alternate_recursively
// (odb/source-files.c in git/git) ignores a chain nested deeper than 5 levels.
// Git reads each file whole; this walk refuses one above maxAlternatesBytes and a
// chain naming more than maxAlternatesDirs object directories in all.
const (
	maxAlternatesDepth = 5
	maxAlternatesBytes = 64 << 10
	maxAlternatesDirs  = 1024
)

// objectsDir is the object directory git is given: cmd passes it as
// GIT_OBJECT_DIRECTORY when Repo sets one, and the alternates check reads the
// same directory.
//
// With no Repo, Dir is checked the way git checks GIT_DIR (setup.c
// is_git_directory, git/git effcdde 413-449: a valid HEAD, then objects/ and
// refs/ in the common directory) and refused when it is not a git directory.
// A linked worktree's git directory holds a "commondir" file naming the
// directory whose objects git uses; it is read as get_common_dir_noenv does
// (setup.c 321-348): present by lstat, read through any symlink, empty or
// unreadable refused (git dies), trailing CR/LF dropped, a relative name taken
// against Dir, and the result realpath'd. A commondir that is not a regular
// file (a FIFO git would block on) is refused.
func (g *GitRepo) objectsDir() (string, error) {
	if g.Repo != nil && g.Repo.ObjectsDir != "" {
		return g.Repo.ObjectsDir, nil
	}
	if g.Repo != nil {
		return filepath.Join(g.Dir, "objects"), nil
	}
	if err := validateHeadRef(filepath.Join(g.Dir, "HEAD")); err != nil {
		return "", fmt.Errorf("gitproto: %s is not a git directory: %w", g.Dir, err)
	}
	common := g.Dir
	if _, err := os.Lstat(filepath.Join(g.Dir, "commondir")); err == nil {
		c, err := readCommonDir(g.Dir)
		if err != nil {
			return "", err
		}
		common = c
	}
	for _, sub := range []string{"objects", "refs"} {
		if fi, err := os.Stat(filepath.Join(common, sub)); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("gitproto: %s is not a git directory: no %s/", g.Dir, sub)
		}
	}
	return filepath.Join(common, "objects"), nil
}

// allowNoTransport is the GIT_ALLOW_PROTOCOL value that allows no transport
// among those named by a "<scheme>::" URL. It does not constrain a helper
// named by remote.<name>.vcs (see checkConfig).
const allowNoTransport = "-"

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("file too large")
)

// openFn opens without blocking (openNonblock, with internal/nonblock.Flag,
// on every platform that has O_NONBLOCK): opening a FIFO with no writer would
// otherwise hang on the open itself.
var openFn = openNonblock

// openRegular opens p and checks the HANDLE (fstat), not the path: a path
// checked by Stat and swapped for a FIFO before the open cannot hang us, since
// the open does not block, and what was opened is what is judged. On wasip1,
// where internal/nonblock.Flag is zero, the open can block, so p is stat'ed
// first and refused unless its WASI file type is a regular file (a FIFO is
// FILETYPE_UNKNOWN there, which the mode alone cannot tell from a regular
// file; see internal/nonblock.IsRegular). A swap between that stat and the
// open is not covered (see internal/nonblock/other.go).
func openRegular(p string, max int64) (*os.File, error) {
	_, bad, serr := nonblock.NotRegular(p)
	if serr != nil {
		return nil, serr
	}
	if bad {
		return nil, errNotRegular
	}
	f, err := openFn(p)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !nonblock.IsRegular(fi) {
		f.Close()
		return nil, errNotRegular
	}
	if fi.Size() > max {
		f.Close()
		return nil, errTooLarge
	}
	return f, nil
}

// Seams for the I/O errors that a stat-checked regular file cannot be made to
// raise in a test.
var (
	readAllFn  = io.ReadAll
	readFullFn = io.ReadFull
	readlinkFn = os.Readlink
)

// readCommonDir is get_common_dir_noenv for a gitdir whose commondir file exists.
func readCommonDir(gitdir string) (string, error) {
	p := filepath.Join(gitdir, "commondir")
	// Stat first for the precise message; openRegular then re-checks the handle
	// it opened, so a file swapped for a FIFO after this check cannot block
	// where the open is non-blocking (not on wasip1: see openRegular).
	fi, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("gitproto: failed to read %s: %w", p, err)
	}
	if !nonblock.IsRegular(fi) {
		return "", fmt.Errorf("gitproto: %s is not a regular file", p)
	}
	if fi.Size() > 4096 {
		return "", fmt.Errorf("gitproto: %s is larger than 4096 bytes", p)
	}
	f, err := openRegular(p, 4096)
	if err != nil {
		return "", fmt.Errorf("gitproto: failed to read %s: %w", p, err)
	}
	defer f.Close()
	b, err := readAllFn(io.LimitReader(f, 4097))
	if err != nil {
		return "", fmt.Errorf("gitproto: failed to read %s: %w", p, err)
	}
	c := strings.TrimRight(string(b), "\r\n")
	if len(b) == 0 || len(b) > 4096 {
		return "", fmt.Errorf("gitproto: failed to read %s: empty or too large", p)
	}
	if !filepath.IsAbs(c) {
		c = gitdir + "/" + c
	}
	r, err := alternates.RealPath(c)
	if err != nil {
		return "", fmt.Errorf("gitproto: %s names %q: %w", p, c, err)
	}
	return r, nil
}

// validateHeadRef is setup.c validate_headref (350-400): HEAD is a symlink to
// "refs/...", or a file holding "ref:" and a name under refs/, or an object
// name in hex.
func validateHeadRef(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t, err := readlinkFn(path)
		if err != nil {
			return err
		}
		if strings.HasPrefix(t, "refs/") {
			return nil
		}
		return errors.New("HEAD is a symlink outside refs/")
	}
	if !nonblock.IsRegular(fi) {
		return errors.New("HEAD is not a regular file")
	}
	f, err := openRegular(path, 1<<62)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 255)
	n, err := readFullFn(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	s := string(buf[:n])
	if rest, ok := strings.CutPrefix(s, "ref:"); ok {
		if strings.HasPrefix(strings.TrimLeft(rest, " \t\n\v\f\r"), "refs/") {
			return nil
		}
	}
	for _, l := range []int{40, 64} {
		if len(s) >= l && isHex(s[:l]) {
			return nil
		}
	}
	return errors.New("HEAD is neither a ref nor an object name")
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// checkAlternates walks the alternates chain as git does (each line of
// info/alternates is an object directory, a relative one resolved against the
// directory that holds the file; blank and # lines skipped; at most
// maxAlternatesDepth levels) and refuses, before any process starts, an
// info/alternates at any level that exists and is not a regular file once
// symlinks are followed (a FIFO or device would block pack-objects forever; a
// symlink to a regular file is fine), a file above maxAlternatesBytes, or a chain
// of more than maxAlternatesDirs directories. A missing file is the normal case.
// A file swapped for a FIFO after this check is not caught.
func (g *GitRepo) checkAlternates() error {
	od, err := g.objectsDir()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	return checkAlternatesAt(od, 0, seen)
}

// alternatesExamineHook, when set (tests only), is called once per object
// directory the walk actually examines.
var alternatesExamineHook func(string)

// readAlternatesFn is a seam: a test forces the read-failure path, which a
// regular file cannot reach once Stat has passed it.
var readAlternatesFn = readAlternates

// readAlternates reads at most maxAlternatesBytes, refusing more.
func readAlternates(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxAlternatesBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxAlternatesBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxAlternatesBytes)
	}
	return b, nil
}

func checkAlternatesAt(objects string, depth int, seen map[string]bool) error {
	if r, err := alternates.RealPath(objects); err == nil {
		objects = r
	}
	objects = filepath.Clean(objects)
	if seen[objects] {
		return nil
	}
	if alternatesExamineHook != nil {
		alternatesExamineHook(objects)
	}
	if seen[objects] = true; len(seen) > maxAlternatesDirs {
		return fmt.Errorf("gitproto: alternates name more than %d object directories", maxAlternatesDirs)
	}
	p := filepath.Join(objects, "info", "alternates")
	fi, err := os.Stat(p)
	switch {
	case err != nil:
		// Missing is the normal case; any other failure to reach the file is
		// what git's open() meets too, and git warns and goes on without it.
		return nil
	case !nonblock.IsRegular(fi):
		return fmt.Errorf("gitproto: %s is not a regular file (%v)", p, fi.Mode().Type())
	case fi.Size() > maxAlternatesBytes:
		return fmt.Errorf("gitproto: %s is larger than %d bytes", p, maxAlternatesBytes)
	}
	f, err := openRegular(p, maxAlternatesBytes)
	if errors.Is(err, errNotRegular) || errors.Is(err, errTooLarge) {
		return fmt.Errorf("gitproto: %s: %w", p, err) // swapped after the stat
	}
	if err != nil {
		return nil // unreadable: git warns and continues (read_alternates)
	}
	b, err := readAlternatesFn(f)
	f.Close()
	if err != nil {
		return fmt.Errorf("gitproto: %s: %w", p, err)
	}
	for _, line := range alternates.Parse(string(b), objects) {
		// git skips an entry that is not a usable directory
		// (odb_files_dir_is_usable) and reads on.
		if st, err := os.Stat(line); err != nil || !st.IsDir() {
			continue
		}
		// Git's depth counts the main store's entries as 0 and ignores the
		// alternates of an entry at depth 5 (depth + 1 > 5); ours is one higher.
		if depth > maxAlternatesDepth {
			return nil // git ignores a chain nested this deep
		}
		if err := checkAlternatesAt(line, depth+1, seen); err != nil {
			return err
		}
	}
	return nil
}

// WritePack implements Repository: natively (internal/packwrite) when it can,
// else with git pack-objects --revs --stdout. See nativepack.go.
func (g *GitRepo) WritePack(ctx context.Context, req PackRequest, w io.Writer) error {
	if done, err := g.writePackNative(ctx, req, w); done {
		return err
	}
	args := []string{"pack-objects", "--revs", "--stdout", "--quiet"}
	if req.Thin {
		args = append(args, "--thin")
	}
	if req.OfsDelta {
		args = append(args, "--delta-base-offset")
	}
	if req.IncludeTag {
		args = append(args, "--include-tag")
	}
	if g.PackThreads > 0 {
		args = append(args, fmt.Sprintf("--threads=%d", g.PackThreads))
	}
	var in strings.Builder
	for _, id := range req.Wants {
		if !ValidOID(id) {
			return fmt.Errorf("gitproto: invalid object id %q", id)
		}
		in.WriteString(id + "\n")
	}
	for _, id := range req.Common {
		if !ValidOID(id) {
			return fmt.Errorf("gitproto: invalid object id %q", id)
		}
		in.WriteString("^" + id + "\n")
	}
	if err := g.checkAlternates(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c, err := g.cmd(ctx, args...) // killed (whole group, unix) when the caller's ctx ends
	if err != nil {
		return err
	}
	c.Stdin = strings.NewReader(in.String())
	errb := &boundedBuffer{max: 4096}
	c.Stderr = errb
	cw := &cancelWriter{w: w, cancel: cancel}
	c.Stdout = cw
	if err := c.Start(); err != nil {
		return err
	}
	waitErr := c.Wait()
	if cw.err != nil {
		return cw.err
	}
	if waitErr != nil {
		return &gitError{args: args, err: waitErr, stderr: errb.String()}
	}
	return nil
}
