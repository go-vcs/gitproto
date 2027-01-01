// Package odb is a read-only, on-disk git object store that implements
// packfile.Store. It reads loose objects (objects/xx/yyyy...) and packs
// (objects/pack/pack-*.pack with their idx v2), in Go: no git binary at run
// time.
//
// Formats: git's gitformat-pack (pack entry header, OFS_DELTA/REF_DELTA, idx
// v2) and gitrepository-layout (objects/ tree).
//
// Out of scope, and refused or ignored explicitly:
//
//   - alternates (objects/info/alternates with an entry): Open refuses, because
//     ignoring them would report present objects as absent. http-alternates are
//     ignored (they are for the HTTP fetcher). objects/info/alternates is
//     checked again before an object is declared absent: with an entry added
//     since Open, that call fails with ErrUnsupported, while the objects the
//     store holds are still read. The object format is checked at Open only;
//   - idx version 1: refused (ErrUnsupported);
//   - SHA-256 repositories (extensions.objectFormat other than sha1 in the
//     repository config): Open refuses;
//   - multi-pack-index, commit-graph, bitmaps, promisor packs: ignored, they
//     are accelerations and every pack keeps its own idx. A pack's .rev file
//     is read only by Locate and ObjectAt (to find an entry's end), and is
//     refused when it is wrong; without one the order is built from the idx;
//   - the idx checksum and the pack checksum are not verified at Open (git does
//     not either); a packed object's SHA-1 is recomputed on every Read instead,
//     unless Limits.TrustPackIndex is set.
//
// # Hostile repository contents
//
// The store assumes the owner of the repository writes its files. Only regular
// files are read: a symlink, a FIFO, a device or a directory in place of a
// pack, an idx, an alternates file or a loose object is refused (a FIFO would
// block forever), without waiting on it. A symlinked directory below the
// objects directory (objects/xx, objects/pack) is followed only while it
// stays inside the objects directory (os.Root), and refused when it leaves it:
// nothing is opened or read through it. On unix a pack the store opened before
// objects/pack became such a link stays in use while the link leads to that
// same file. The repository config, which is outside the objects directory, is
// read after following a symlink, but only if it is a regular file.
//
// Errors carry file-system paths, the content of objects/info/alternates and a
// few bytes of a corrupt object header: they are for the operator's log, and
// must not be relayed to a remote client as they are.
//
// # Memory
//
// Every live pack's idx is held in memory (Limits.MaxIdxBytes each,
// Limits.MaxIdxTotalBytes together), and so are the bases of the delta chains
// read last (Limits.DeltaCacheBytes, off with Limits.NoDeltaCache). One call
// peaks at about three MaxObjectBytes (a base, a delta and a result), per
// concurrent call.
package odb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-vcs/gitproto/internal/alternates"
	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/packfile"
)

// ErrUnsupported: the repository uses a feature this store does not read.
var ErrUnsupported = errors.New("odb: unsupported repository feature")

// ErrClosed: the store was closed.
var ErrClosed = errors.New("odb: store is closed")

func wrapf(err error, format string, a ...any) error {
	return fmt.Errorf("%w: %s", err, fmt.Sprintf(format, a...))
}

// Limits bounds what one store and one call may spend. A zero field takes its
// default; a negative one is an error.
type Limits struct {
	// MaxObjectBytes is the largest object, delta result or delta payload the
	// store reconstructs (default 64 MiB, at most 2 GiB - 1). Read's own max is
	// clamped to it.
	MaxObjectBytes int
	// MaxInflateBytes bounds the bytes one call inflates: the declared size of
	// every pack entry and loose object it reads, a delta chain's base and
	// payloads together (default 4 x MaxObjectBytes).
	MaxInflateBytes int64
	// MaxDeltaWork bounds the bytes one call materialises by applying deltas,
	// the sum of the size of every intermediate result (default 256 x
	// MaxObjectBytes, about 16 GiB with the default MaxObjectBytes: a chain of
	// 250 objects of the largest size still fits). It is what stops a chain of
	// tiny deltas over one big base from making a call copy depth x size bytes,
	// but one Read may still copy that much: a server should lower it or give
	// each call a context deadline.
	MaxDeltaWork int64
	// MaxDeltaDepth bounds a delta chain (default 4095, git's own maximum
	// pack depth; its default is 50).
	MaxDeltaDepth int
	// MaxIdxBytes bounds one pack index, which is held in memory (default 1 GiB).
	MaxIdxBytes int64
	// MaxIdxTotalBytes bounds the pack indexes held in memory together (default
	// 2 x MaxIdxBytes).
	MaxIdxTotalBytes int64
	// MaxPacks bounds the packs held open at once (default 1024). Only packs
	// that are on disk count: one that gc or repack deleted is dropped at the
	// next scan.
	MaxPacks int
	// DeltaCacheBytes bounds the bases of delta chains the store keeps in
	// memory between calls, the least recently used dropped first (default 96
	// MiB, git's core.deltaBaseCacheLimit). It counts their bytes and a fixed
	// overhead for each, not what the allocator rounds up: the memory in use can
	// be about a quarter more. A call that finds a base there is charged for the
	// whole chain, so every limit refuses it as if it had read the pack. It does
	// not read the pack below that base, so damage done there since goes unseen.
	DeltaCacheBytes int64
	// NoDeltaCache turns the delta base cache off: every call reads its chain
	// down to the base.
	NoDeltaCache bool
	// TrustPackIndex turns off the check that a packed object hashes to the id
	// the idx gave it. By default every packed object Read returns is hashed
	// (SHA-1DC, as git does) and a mismatch is refused, because an idx written
	// by the repository owner could otherwise make the store return arbitrary
	// content under any id. Set it for a store whose packs the server indexed
	// itself. Loose objects are always verified.
	TrustPackIndex bool
}

// intBits is the width of int, a variable so a test can take the 32-bit path.
var intBits = strconv.IntSize

// maxIdxCeiling is the largest MaxIdxBytes accepted: one byte under what a
// slice can hold on 32 bits, 1 EiB on 64 (so that 2x it and +1 cannot overflow).
func maxIdxCeiling() int64 {
	if intBits == 32 {
		return math.MaxInt32 - 1
	}
	return 1 << 60
}

func (l Limits) withDefaults() (Limits, error) {
	if l.MaxObjectBytes < 0 || l.MaxInflateBytes < 0 || l.MaxDeltaWork < 0 || l.MaxDeltaDepth < 0 ||
		l.MaxIdxBytes < 0 || l.MaxIdxTotalBytes < 0 || l.MaxPacks < 0 {
		return l, errors.New("odb: negative limit")
	}
	if l.DeltaCacheBytes < 0 {
		return l, errors.New("odb: negative DeltaCacheBytes")
	}
	if l.DeltaCacheBytes == 0 {
		l.DeltaCacheBytes = 96 << 20
	}
	if l.MaxObjectBytes == 0 {
		l.MaxObjectBytes = 64 << 20
	}
	if int64(l.MaxObjectBytes) > 1<<31-1 {
		return l, errors.New("odb: MaxObjectBytes above 2 GiB - 1")
	}
	if l.MaxInflateBytes == 0 {
		l.MaxInflateBytes = 4 * int64(l.MaxObjectBytes)
	}
	if l.MaxDeltaWork == 0 {
		// 256 = git's own ceiling on a chain it writes (pack-objects --depth
		// is at most 4095, in practice 50, and 250 for the old gc
		// --aggressive): a chain of that depth over an object of the largest
		// size allowed is read with the defaults.
		l.MaxDeltaWork = 256 * int64(l.MaxObjectBytes)
	}
	if l.MaxDeltaDepth == 0 {
		l.MaxDeltaDepth = 4095
	}
	// An idx is read into one slice, so its bound must fit the address space,
	// with the byte that detects a file that grew, and the sums below must not
	// overflow.
	if l.MaxIdxBytes == 0 {
		l.MaxIdxBytes = 1 << 30
		if intBits == 32 {
			l.MaxIdxBytes = 1 << 27
		}
	}
	if l.MaxIdxBytes > maxIdxCeiling() {
		return l, errors.New("odb: MaxIdxBytes does not fit the address space")
	}
	if l.MaxIdxTotalBytes == 0 {
		l.MaxIdxTotalBytes = 2 * l.MaxIdxBytes // cannot overflow: the ceiling is 2^60
	}
	if l.MaxPacks == 0 {
		l.MaxPacks = 1024
	}
	return l, nil
}

const (
	// settleWindow: a directory whose mtime is older than this at the time it
	// was listed is "settled" (git's racily-clean rule for its index): any
	// change after the listing gets a later mtime, whatever the file system's
	// timestamp granularity, so an unchanged settled directory need not be
	// listed again.
	settleWindow = 2 * time.Second
)

// mtimeTick is longer than the step of the clock that stamps a directory: up to
// 10 ms on Linux, 15.6 ms on Windows. Two changes within a step leave the same
// mtime, so the stat of a directory that changed less than this before it was
// listed cannot show that it stood still. A variable so a test can change it.
var mtimeTick = 20 * time.Millisecond

// maxPackDirEntries bounds the entries read from objects/pack. A variable so a
// test can lower it.
var maxPackDirEntries = 1 << 16

// listed is a test seam, called at each listing of objects/pack.
var listed = func() {}

// openProbe is a test seam: a test makes the probe fail to open.
var openProbe = newDirProbe

// Store is an object store over one objects directory. It is safe for
// concurrent use.
type Store struct {
	dir   string
	root  *os.Root
	probe *dirProbe // on root's directory, for packCurrent
	lim   Limits

	closed  atomic.Bool
	started atomic.Uint64 // scans begun, counted under mu
	packs   atomic.Pointer[packSet]
	stale   atomic.Bool // a lookup found its object in a pack whose file is gone or replaced
	bases   *baseCache  // nil with NoDeltaCache; its lock is taken after mu, never before

	mu       sync.Mutex // serializes scans and guards what follows
	known    map[string]*pack
	bad      map[string]badPack // packs that failed, by name
	idxTotal int64
	sig      dirSig
	lastErr  error
}

// packSet is what a scan publishes. The list and partial are one value, because a
// lookup can run between the scans of two other calls: read apart, they could come
// from different scans.
type packSet struct {
	list []*pack // sorted by name
	// partial: the scan may have missed a pack. Packs moved while it listed or
	// loaded them, or it was stopped, or it failed. An object that is not in list
	// is not known to be absent.
	partial bool
	// again is when a new scan can tell more, if the directory had changed less than
	// mtimeTick before this one.
	again time.Time
}

// badPack remembers a pack that failed to load, with the stat of both files, so
// an unchanged one is not read and validated again by every miss.
type badPack struct {
	pack, idx fs.FileInfo
	err       error
}

// dirSig is what a scan saw of objects/pack, kept when its answer holds for as
// long as the directory does not change.
type dirSig struct {
	fi      fs.FileInfo
	settled bool
	err     error // a remembered bad pack's error or a limit's, when that is all the scan found
	cut     bool  // the listing stopped at a limit, so the known packs were not checked
	held    int64 // idxTotal when a pack was last refused for MaxIdxTotalBytes, else 0
}

var _ packfile.Store = (*Store)(nil)

// Open opens the objects directory (".git/objects"). It loads every pack index
// present, validating each completely.
//
// The directory is resolved once, here; the config beside it (".git/config",
// outside the objects directory) is read by path. A caller that has already
// validated the repository holds a directory handle instead: see OpenRoot.
func Open(objectsDir string, lim Limits) (*Store, error) {
	return OpenContext(context.Background(), objectsDir, lim)
}

// OpenContext is Open with a context: the loading of the pack indexes, which
// reads every one of them, stops with the context's error once ctx is done, and
// the store is not returned.
func OpenContext(ctx context.Context, objectsDir string, lim Limits) (*Store, error) {
	lim, err := lim.withDefaults()
	if err != nil {
		return nil, err
	}
	fi, err := sys.statPath(objectsDir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("odb: %s is not a directory", objectsDir)
	}
	root, err := sys.openBase(objectsDir)
	if err != nil {
		return nil, err
	}
	defer root.Close() // the store holds its own handle on the same directory
	return openRoot(ctx, root, objectsDir, lim, func() error { return checkConfig(objectsDir) })
}

// OpenRoot opens the objects directory that root is a handle on, so that
// nothing is resolved by path again: a caller that has checked the directory
// (repository discovery) closes the window between that check and this use, and
// a rename or symlink swap of the path afterwards cannot redirect the store.
//
// The caller keeps ownership of root and may close it at any time after
// OpenRoot returns: the store opens its own handle on the same directory
// (root.OpenRoot(".")) and closes that one in Close. root must be a handle on
// the objects directory itself, not on the repository.
//
// OpenRoot refuses objects/info/alternates entries and reads no configuration:
// the repository's config and object format lie outside the objects directory,
// so they are the caller's to validate (Open does it for its path). A caller
// that has not checked that objectFormat is sha1 must not use OpenRoot.
func OpenRoot(root *os.Root, lim Limits) (*Store, error) {
	return OpenRootContext(context.Background(), root, lim)
}

// OpenRootContext is OpenRoot with a context, as OpenContext is to Open.
func OpenRootContext(ctx context.Context, root *os.Root, lim Limits) (*Store, error) {
	if root == nil {
		return nil, errors.New("odb: OpenRoot: nil root")
	}
	lim, err := lim.withDefaults()
	if err != nil {
		return nil, err
	}
	return openRoot(ctx, root, root.Name(), lim, nil)
}

// openRoot is the one implementation behind Open and OpenRoot. extra, when not
// nil, runs after the alternates check (Open's by-path config check).
func openRoot(ctx context.Context, held *os.Root, name string, lim Limits, extra func() error) (*Store, error) {
	root, err := held.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	if err := checkAlternates(root, name); err != nil {
		root.Close()
		return nil, err
	}
	if extra != nil {
		if err := extra(); err != nil {
			root.Close()
			return nil, err
		}
	}
	probe, err := openProbe(root)
	if err != nil {
		root.Close()
		return nil, err
	}
	s := &Store{dir: name, root: root, probe: probe, lim: lim, known: map[string]*pack{}, bad: map[string]badPack{}}
	if !lim.NoDeltaCache {
		s.bases = newBaseCache(lim.DeltaCacheBytes)
	}
	s.packs.Store(&packSet{})
	if err := s.rescan(ctx, forceScan); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the pack files; a pack a call in flight still reads is closed
// when that call returns. Every later call fails with ErrClosed.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Swap(true) {
		return nil
	}
	s.bases.close()
	var first error
	for _, p := range s.known {
		if err := p.unref(); err != nil && first == nil {
			first = err
		}
	}
	s.known, s.bad, s.idxTotal, s.sig = map[string]*pack{}, map[string]badPack{}, 0, dirSig{}
	s.packs.Store(&packSet{})
	if err := s.probe.close(); err != nil && first == nil {
		first = err
	}
	if err := s.root.Close(); err != nil && first == nil {
		first = err
	}
	return first
}

const maxSmallFile = 1 << 20

// readSmall reads at most maxSmallFile bytes from a regular file f.
func readSmall(f *os.File, name string) ([]byte, error) {
	b, err := sys.readAll(io.LimitReader(f, maxSmallFile+1), 512)
	if err != nil {
		return nil, err
	}
	if len(b) > maxSmallFile {
		return nil, wrapf(packfile.ErrLimit, "%s is larger than %d bytes", name, maxSmallFile)
	}
	return b, nil
}

// readConfig reads the repository config, which lies outside the objects
// directory. A symlink is followed, as git does, but the file must be regular,
// and it is opened without waiting on a FIFO wherever internal/nonblock.Flag is
// O_NONBLOCK. On wasip1 (Flag is zero) the path is stat'ed first and refused
// unless its WASI file type is a regular file (see internal/nonblock.IsRegular
// and internal/nonblock/other.go).
func readConfig(path string) ([]byte, error) {
	mode, bad, serr := nonblock.NotRegular(path)
	if serr != nil {
		return nil, serr
	}
	if bad {
		return nil, corrupt("repository config is not a regular file (%v)", mode.Type())
	}
	f, err := sys.openPath(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := sys.stat(f)
	if err != nil {
		return nil, err
	}
	if !nonblock.IsRegular(fi) {
		return nil, corrupt("repository config is not a regular file (%v)", fi.Mode().Type())
	}
	return readSmall(f, path)
}

func configPath(objectsDir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(objectsDir)), "config")
}

// checkAlternates refuses an objects/info/alternates that git would read an
// entry from. What counts as an entry is git's own parse (parse_alternates,
// ported once in internal/alternates, shared with gitproto's alternates walk):
// only a "#" in column 0 is a comment, a line of blanks or one with leading
// blanks is a path, and an entry that does not resolve is skipped as git skips
// it. name is the objects directory, the base of a relative entry.
func checkAlternates(root *os.Root, name string) error {
	f, _, err := openRegular(root, "info/alternates", "objects/info/alternates")
	switch {
	case err == nil:
		alt, rerr := readSmall(f, "objects/info/alternates")
		f.Close()
		if rerr != nil {
			return rerr
		}
		if l := alternates.Parse(string(alt), name); len(l) > 0 {
			return wrapf(ErrUnsupported, "objects/info/alternates lists %q: alternates are not read", l[0])
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return nil
}

// checkConfig refuses a non-SHA-1 object format in the config beside the
// objects directory.
func checkConfig(objectsDir string) error {
	cfg, err := readConfig(configPath(objectsDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if f := objectFormat(string(cfg)); f != "" && !strings.EqualFold(f, "sha1") {
		return wrapf(ErrUnsupported, "extensions.objectFormat = %s", f)
	}
	return nil
}

// objectFormat returns the value of [extensions] objectFormat in a git config,
// or "" when it is not set. Section and key names are case-insensitive; a
// quoted value is unquoted; a trailing comment is dropped.
func objectFormat(cfg string) string {
	in := false
	for _, l := range strings.Split(cfg, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' || l[0] == ';' {
			continue
		}
		if l[0] == '[' {
			end := strings.IndexByte(l, ']')
			if end < 0 {
				in = false
				continue
			}
			in = strings.EqualFold(strings.TrimSpace(l[1:end]), "extensions")
			l = strings.TrimSpace(l[end+1:])
			if l == "" {
				continue
			}
		}
		if !in {
			continue
		}
		k, v, _ := strings.Cut(l, "=")
		if !strings.EqualFold(strings.TrimSpace(k), "objectformat") {
			continue
		}
		if i := strings.IndexAny(v, "#;"); i >= 0 {
			v = v[:i]
		}
		return strings.Trim(strings.TrimSpace(v), `"`)
	}
	return ""
}

// forceScan is the rescan argument that always scans (Open).
const forceScan = ^uint64(0)

// rescan makes the packs held match objects/pack (git's reprepare_packed_git).
// seq is s.started as the caller read it AFTER its lookup missed: when a scan
// began after that, its listing is no older than the miss and has completed,
// so the caller shares its result; a scan that merely finished after the caller
// started, but began before the miss, could have listed the directory before
// the pack was installed, and is not enough. With forceScan it always scans.
//
// A pack that is malformed fails the scan, and the scan loads the rest: a store
// never answers "absent" because it skipped a pack it could not read. The
// failure is remembered with the stat of the two files, so an unchanged bad
// pack is not read again by every miss, and an unchanged settled directory is
// not listed again (settleWindow). A limit fails the scan in the same way: the
// limits do not change after Open, so its error stands until the directory
// changes or the room held under MaxIdxTotalBytes shrinks.
//
// ctx bounds the scan: a scan that ctx stops returns ctx's error and is not
// shared with the callers that arrive after it (they scan for themselves).
func (s *Store) rescan(ctx context.Context, seq uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return ErrClosed
	}
	if seq != forceScan && s.started.Load() != seq && !isCtxErr(s.lastErr) {
		return s.lastErr
	}
	s.started.Add(1)
	s.lastErr = s.scan(ctx)
	return s.lastErr
}

// isCtxErr reports a context's own error: what a scan that was stopped
// returns, and no answer about the directory.
func isCtxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func sameStat(a, b fs.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// readDir is a test seam: one read of a listing of objects/pack.
var readDir = (*os.File).ReadDir

// listPacks returns the base names (pack-xxx) of the idx files in objects/pack.
func (s *Store) listPacks(ctx context.Context, d *os.File) ([]string, error) {
	var names []string
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ents, err := readDir(d, 1024)
		for _, e := range ents {
			if total++; total > maxPackDirEntries {
				return nil, limitf("objects/pack holds more than %d entries", maxPackDirEntries)
			}
			if n := e.Name(); strings.HasPrefix(n, "pack-") && strings.HasSuffix(n, ".idx") {
				names = append(names, strings.TrimSuffix(n, ".idx"))
			}
		}
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// packsMoved reports whether objects/pack may have changed since it had the stat
// fi and was listed as names. A listing takes several reads, and a repack between
// two of them can put the new pack where the listing has been and delete the old
// one before the listing comes to it: names then holds neither. names is sorted.
//
// The stat tells, if the directory had not changed for mtimeTick when it was listed.
// Some file systems keep coarser times, up to the 2 s of settleWindow: a directory
// that is not settled is listed again, and its stat read after that.
//
// The error is that of ctx, and only that.
func (s *Store) packsMoved(ctx context.Context, fi fs.FileInfo, settled bool, names []string) (bool, error) {
	if now, _ := s.root.Stat("pack"); !sameStat(fi, now) {
		return true, nil
	}
	if settled {
		return false, nil
	}
	d, _, err := openDir(s.root, "pack", "objects/pack")
	if err != nil {
		return true, nil
	}
	defer d.Close()
	again, err := s.listPacks(ctx, d)
	if isCtxErr(err) {
		return true, err
	}
	sort.Strings(again)
	now, _ := s.root.Stat("pack")
	return err != nil || !slices.Equal(names, again) || !sameStat(fi, now), nil
}

func (s *Store) scan(ctx context.Context) error {
	d, dfi, err := openDir(s.root, "pack", "objects/pack")
	var names []string
	var sig dirSig
	// skipped: a pack moved or went away before it was listed or loaded. What a
	// repack put in its place may be missing from the listing, so a lookup that
	// misses after this scan says nothing yet.
	skipped, settled := false, false
	var again time.Time
	if err == nil {
		defer d.Close()
		if sameStat(s.sig.fi, dfi) && s.sig.settled && s.badUnchanged() {
			return s.sig.err
		}
		// Cleared before the known packs are checked below: a lookup that marks
		// the store from here on costs at most one more listing.
		s.stale.Store(false)
		// dfi was read before the listing: a change in between shows as a
		// later mtime at the next scan, never as a missed one.
		listedAt := time.Now()
		still := listedAt.Sub(dfi.ModTime())
		settled = still > settleWindow
		listed()
		names, err = s.listPacks(ctx, d)
		sort.Strings(names)
		afterList()
		// A directory removed while it is listed reads as "not exist" on Linux
		// and as an empty one on macOS. Neither says what a directory with this
		// stat holds, so the signature needs a listing that ended or reached a
		// limit, and objects/pack still being the directory that was listed.
		now, statErr := s.root.Stat("pack")
		if (err == nil || errors.Is(err, packfile.ErrLimit)) && statErr == nil && sameStat(dfi, now) {
			sig = dirSig{fi: dfi, settled: settled, err: err, cut: err != nil}
		}
		if err == nil {
			// An mtime ahead of the clock is no sign of a recent change, and
			// waiting would not make it older.
			if still >= 0 && still < mtimeTick {
				again = listedAt.Add(mtimeTick - still)
				skipped = true
			} else {
				skipped, err = s.packsMoved(ctx, dfi, settled, names)
			}
		}
	}
	s.sig = dirSig{}
	if errors.Is(err, packfile.ErrLimit) {
		// The listing was not read to its end, so nothing is known of the bad
		// packs: forget them, or one that is gone would unsettle the directory.
		clear(s.bad)
		s.sig = sig
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	live := make(map[string]bool, len(names))
	for _, n := range names {
		live[n] = true
	}
	changed := false
	// A pack whose idx is gone from the directory was deleted (gc, repack):
	// let it go, its descriptor and idx with it, once no call reads it. So is
	// one whose file is gone or is another file now: its idx may still be
	// listed, and a repack can install a new pack under the same name.
	var gone []*pack
	for name, p := range s.known {
		if !live[name] || !s.packCurrent(p) {
			delete(s.known, name)
			s.idxTotal -= p.idxBytes
			gone = append(gone, p)
			p.unref()
			changed = true
		}
	}
	if len(gone) > 0 { // most scans drop no pack, and need not go over the cache
		s.bases.retire(gone)
	}
	// A bad pair that changed is forgotten here, not where the loop below comes to
	// it: a scan that stops at MaxPacks may never do so, and a changed pair still
	// remembered brings the listing back at every miss.
	for name, b := range s.bad {
		if !live[name] || !s.badCurrent(name, b) {
			delete(s.bad, name)
		}
	}
	var first, stopped error
	lone := false   // an idx was listed whose pack is not there
	onlyBad := true // every error so far is a remembered bad pack, unchanged, or a limit
	note := func(err error) {
		if first == nil {
			first = err
		}
		if !errors.Is(err, packfile.ErrLimit) {
			onlyBad = false
		}
	}
	for _, name := range names {
		if stopped = ctx.Err(); stopped != nil {
			break // what was loaded stays and is published below; no signature is kept
		}
		if s.known[name] != nil {
			continue
		}
		pi, err := s.root.Lstat("pack/" + name + ".pack")
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) { // git installs the pack before its idx; a lone idx is not a pack yet
				note(err)
			}
			// The pack a bad pair was remembered with is not there, or cannot be
			// examined. Remembered still, it would bring the listing back at every
			// miss.
			delete(s.bad, name)
			afterNoPack()
			// The listing held the idx. If it is gone too, this is no lone idx but
			// files that moved, perhaps the whole directory, and they can come back
			// with the directory's stat as it was.
			if _, err := s.root.Lstat("pack/" + name + ".idx"); err != nil {
				sig = dirSig{}
				skipped = true
			}
			// They can be back already, between the two calls above: the idx is
			// there, and so is the pack. Only a pack still absent makes a lone idx.
			if _, err := s.root.Lstat("pack/" + name + ".pack"); !errors.Is(err, fs.ErrNotExist) {
				sig = dirSig{}
				skipped = true
			}
			lone = true
			continue
		}
		ii, err := s.root.Lstat("pack/" + name + ".idx")
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				note(err)
			}
			sig = dirSig{} // listed a moment ago and gone: something moved, as above
			skipped = true
			continue
		}
		if b, ok := s.bad[name]; ok && sameStat(b.pack, pi) && sameStat(b.idx, ii) {
			if first == nil {
				first = b.err
			}
			continue
		}
		if len(s.known) >= s.lim.MaxPacks {
			note(limitf("more than %d packs", s.lim.MaxPacks))
			break
		}
		if ii.Mode().IsRegular() && ii.Size() <= s.lim.MaxIdxBytes && ii.Size() > s.lim.MaxIdxTotalBytes-s.idxTotal {
			note(limitf("pack indexes would hold more than %d bytes in memory", s.lim.MaxIdxTotalBytes))
			sig.held = s.idxTotal // only grows during a scan, so the last refusal covers the earlier ones
			continue
		}
		beforeLoad()
		p, err := s.openPack(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// Lstat has just seen both files, so something moved. A
				// directory renamed away and back shows the same stat again:
				// only this says that the pack was skipped unread.
				sig = dirSig{}
				skipped = true
				continue
			}
			if errors.Is(err, packfile.ErrCorrupt) || errors.Is(err, packfile.ErrLimit) || errors.Is(err, ErrUnsupported) {
				// Remembered from now on: the next scan skips it while its
				// two files keep their stat, so it does not unsettle the directory.
				s.bad[name] = badPack{pack: pi, idx: ii, err: err}
				if first == nil {
					first = err
				}
				continue
			}
			note(err)
			continue
		}
		delete(s.bad, name)
		s.known[name] = p
		s.idxTotal += p.idxBytes
		changed = true
	}
	// A lone idx can also be what is left of a pack whose .pack was deleted since the
	// listing, and the pack that replaces it is then not in names. Asked once, not for
	// each: it can cost a listing.
	if lone && !skipped && stopped == nil {
		skipped, stopped = s.packsMoved(ctx, dfi, settled, names)
	}
	// A scan that was stopped or failed says so to its own caller. Partial says it to
	// the others, whose own scan was good and whose lookup reads this set.
	set := &packSet{list: s.packs.Load().list, partial: skipped || stopped != nil || first != nil, again: again}
	if changed {
		next := make([]*pack, 0, len(s.known))
		for _, p := range s.known {
			next = append(next, p)
		}
		sort.Slice(next, func(i, j int) bool { return next[i].name < next[j].name })
		set.list = next
	}
	s.packs.Store(set)
	if stopped != nil {
		return stopped
	}
	// A directory removed while its packs were opened made each of them look not
	// there yet, and they were skipped without an error: that says nothing of a
	// directory that shows this stat again. A failed Stat gives no FileInfo, which
	// is no match either. Nor is a signature kept by a scan that saw packs move: the
	// directory can have its old time back by now.
	beforeKeep()
	if now, _ := s.root.Stat("pack"); skipped || !sameStat(dfi, now) {
		sig = dirSig{}
	}
	// A remembered bad pack or a limit does not keep the directory from
	// settling: the signature is kept with the error, and badUnchanged re-stats
	// those packs and looks at the room.
	if first == nil || onlyBad {
		sig.err = first
		s.sig = sig
	}
	return first
}

// badUnchanged reports whether every remembered bad pack still has the stat it
// was remembered with, two Lstat calls per bad pack, so that a settled
// directory is not listed again for the sake of one corrupt pair. It is false
// too when a pack was refused for MaxIdxTotalBytes and room has been given back
// since: endRevTurn does that while the directory stands still.
//
// It is false as well when a lookup found its object in a pack that is no longer
// the file on disk: a pack replaced under its own name, with the directory's time
// put back, leaves the directory's stat as it was. A listing that stopped at a
// limit cannot drop that pack, so listing again would not help.
func (s *Store) badUnchanged() bool {
	if s.stale.Load() && !s.sig.cut {
		return false
	}
	if s.idxTotal < s.sig.held {
		return false
	}
	for name, b := range s.bad {
		if !s.badCurrent(name, b) {
			return false
		}
	}
	return true
}

// badCurrent reports whether both files of a remembered bad pack still have the
// stat they were remembered with.
func (s *Store) badCurrent(name string, b badPack) bool {
	pi, err := s.root.Lstat("pack/" + name + ".pack")
	if err != nil || !sameStat(b.pack, pi) {
		return false
	}
	ii, err := s.root.Lstat("pack/" + name + ".idx")
	if err != nil || !sameStat(b.idx, ii) {
		return false
	}
	return true
}

func (s *Store) openPack(name string) (*pack, error) {
	pf, fi, err := openRegular(s.root, "pack/"+name+".pack", "pack "+name)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			pf.Close()
		}
	}()
	if fi.Size() < packHeader+packTrailer {
		return nil, corrupt("pack %s is smaller than its %d bytes of header and checksum", name, packHeader+packTrailer)
	}
	var hdr [packHeader]byte
	if _, err := sys.readAt(pf, hdr[:], 0); err != nil {
		return nil, err
	}
	if string(hdr[:4]) != "PACK" || hdr[4] != 0 || hdr[5] != 0 || hdr[6] != 0 || hdr[7] != 2 && hdr[7] != 3 {
		return nil, corrupt("pack %s has a bad header", name)
	}
	var sum [packTrailer]byte
	if _, err := sys.readAt(pf, sum[:], fi.Size()-packTrailer); err != nil {
		return nil, err
	}

	xf, xi, err := openRegular(s.root, "pack/"+name+".idx", "idx of pack "+name)
	if err != nil {
		return nil, err
	}
	defer xf.Close()
	if xi.Size() > s.lim.MaxIdxBytes {
		return nil, limitf("idx of pack %s is %d bytes, bound is %d", name, xi.Size(), s.lim.MaxIdxBytes)
	}
	data, err := sys.readAll(io.LimitReader(xf, s.lim.MaxIdxBytes+1), xi.Size())
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > s.lim.MaxIdxBytes {
		return nil, limitf("idx of pack %s grew past %d bytes", name, s.lim.MaxIdxBytes)
	}
	x, err := parseIdx(data, fi.Size())
	if err != nil {
		return nil, wrapf(err, "idx of pack %s", name)
	}
	count := uint32(hdr[8])<<24 | uint32(hdr[9])<<16 | uint32(hdr[10])<<8 | uint32(hdr[11])
	if int64(count) != int64(x.n) {
		return nil, corrupt("pack %s holds %d objects, its idx lists %d", name, count, x.n)
	}
	if sum != x.packSum {
		return nil, corrupt("idx of pack %s carries another pack's checksum", name)
	}
	ok = true
	p := &pack{name: name, f: pf, fi: fi, size: fi.Size(), idx: x, idxBytes: int64(len(data))}
	p.refs.Store(1)
	return p, nil
}

// packCurrent reports whether the pack file is still the file the store opened.
// The open descriptor keeps a deleted file readable, so without this a store
// that outlives a gc keeps answering from a pack the repository no longer has.
func (s *Store) packCurrent(p *pack) bool {
	return s.probe.same("pack/"+p.name+".pack", p.fi)
}

// findPacked finds id in the packs and takes a reference on the pack that
// holds it, for the lease's lifetime.
//
// A pack whose file is gone is skipped, so the lookup misses and missRescan
// drops it. git does the same check: packfile_fill_entry (packfile.c) says "We
// better make sure the packfile is still here and can be accessed before
// supplying that answer, as it may have been deleted since the index was
// loaded!". Its is_pack_valid takes an already open pack as valid (pack_fd !=
// -1), which suits a process that lives for one request; this store lives as
// long as the repository, so it stats on every hit (see dirProbe).
//
// Such a pack also marks the store stale, so that the rescan lists a directory
// that looks unchanged. Only the ids the old idx lists can do that: a pack of the
// same name with other objects goes unseen until the directory's stat changes. git
// names a pack after its content, so it does not write one.
func (s *Store) findPacked(l *lease, id packfile.ID) (*pack, int64, bool) {
	set := s.packs.Load()
	for _, p := range set.list {
		if i, ok := p.idx.lookup(id); ok && s.packCurrent(p) && l.take(p) {
			return p, p.idx.offset(i), true
		} else if ok {
			l.gone = true
			s.stale.Store(true) // or a scan has just dropped p: then one listing too many
		}
	}
	if set.partial {
		l.gone = true
		l.again = set.again
	}
	return nil, 0, false
}

// afterList and beforeLoad are test seams: a scan calls the first once it has
// listed objects/pack, the second between its look at a pack's two files and their
// opening.
var afterList, beforeLoad = func() {}, func() {}

// maxMoves is how many more times a lookup lists objects/pack because a pack was
// deleted under it. Each time takes another gc or repack that ends between a scan
// and the lookup after it.
const maxMoves = 16

// moving is the answer when maxMoves was not enough. The object may well exist, so
// it is not packfile.ErrNotFound.
func moving(id packfile.ID) error {
	return fmt.Errorf("odb: objects/pack kept changing while %s was looked up", id)
}

// afterMiss is a test seam, called between a lookup that missed and the scan.
var afterMiss = func() {}

// afterNoPack is a test seam, called when a scan found no pack file for a listed
// idx, before it looks at that idx.
var afterNoPack = func() {}

// beforeKeep is a test seam, called before a scan looks at objects/pack for the last
// time, to decide whether its signature is kept.
var beforeKeep = func() {}

// missRescan rescans after a lookup missed (or found a REF_DELTA base in
// neither a pack nor a loose file): a pack installed since the last scan, by a
// gc or a push, may hold the object.
//
// It first waits, at most mtimeTick, until a scan can tell more than the one the
// lookup used. Only a lookup that missed pays for that, and it holds no lock.
func (s *Store) missRescan(ctx context.Context, l *lease) error {
	afterMiss()
	if d := time.Until(l.again); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.rescan(ctx, s.started.Load())
	afterRescan()
	return err
}

// afterRescan is a test seam, called between that scan and the lookup after it.
var afterRescan = func() {}

// checkAbsent is asked once the last lookup has missed, before the object is
// declared absent. An alternate added since Open may hold it, so the store
// refuses to answer, as Open refuses such a repository. It comes after the
// lookup, not before: an object moved to an alternate meanwhile is not called
// absent either. Without an alternates file it costs one Lstat per absent
// object; with one, the file is read each time.
//
// packfile.Index asks the store for a delta base before it knows whether the
// pack itself will produce it, so once an alternate exists it can refuse a pack
// that needs nothing from the alternate.
func (s *Store) checkAbsent() error { return checkAlternates(s.root, s.dir) }

// retry reports whether a first lookup, ending in err, is worth a rescan and a
// second lookup.
func retry(err error) bool {
	return err == nil || errors.Is(err, packfile.ErrMissingBase)
}

// mapClosed turns the file-system "already closed" error that a call racing
// Close gets from the os.Root or a pack file into ErrClosed.
func (s *Store) mapClosed(err error) error {
	if err != nil && (errors.Is(err, fs.ErrClosed) || errors.Is(err, os.ErrClosed)) && s.closed.Load() {
		return ErrClosed
	}
	return err
}

// Type implements packfile.Store.
func (s *Store) Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	t, ok, err := s.typeOf(ctx, id)
	return t, ok, s.mapClosed(err)
}

func (s *Store) typeOf(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	if s.closed.Load() {
		return 0, false, ErrClosed
	}
	l := &lease{}
	defer l.release()
	t, ok, err := s.lookupType(ctx, l, id)
	if ok || !retry(err) {
		return t, ok, err
	}
	for n := 0; ; n++ {
		if err := s.missRescan(ctx, l); err != nil {
			return 0, false, err
		}
		l.gone = false
		t, ok, err = s.lookupType(ctx, l, id)
		if ok || !l.gone || !retry(err) {
			break
		}
		if n == maxMoves {
			return 0, false, moving(id)
		}
	}
	if err != nil || ok {
		return t, ok, err
	}
	return 0, false, s.checkAbsent()
}

func (s *Store) lookupType(ctx context.Context, l *lease, id packfile.ID) (packfile.Type, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if p, off, ok := s.findPacked(l, id); ok {
		t, err := s.typeOfPacked(ctx, l, p, off)
		return t, err == nil, err
	}
	t, _, ok, err := s.readLoose(ctx, id, 0, nil, true)
	return t, ok && err == nil, err
}

// Read implements packfile.Store. max is clamped to Limits.MaxObjectBytes. A
// missing object wraps packfile.ErrNotFound. A miss always rescans
// objects/pack before it answers, so packs installed after Open (by a gc, a
// push) are found. If the repository gained an alternate since Open, a miss is
// ErrUnsupported instead: the alternate may hold the object. Packs that keep
// moving during the call make it look again, a bounded number of times; after
// that it fails with an error that does not wrap packfile.ErrNotFound. Type and
// Locate do the same.
func (s *Store) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	return s.ReadWithin(ctx, id, max, nil)
}

// ReadWithin is Read for a caller that bounds the delta work of several calls
// together. *work is what is left of it. An object that is stored as a delta is
// charged, along its chain, the size of every delta, of every result and of the
// object the chain ends at, and LinkWork for each delta; any other is free. A
// call that needs more than is left fails with packfile.ErrLimit, and a call that
// fails, for that or any other reason, keeps what it had charged, which depends
// on what the delta base cache held; what a call needs does not. The charge is
// for the chain this call goes through, which a pack installed since the object
// was located can change. A call that looks again because packs moved is charged
// for each attempt. A nil work is no bound but the store's own limits,
// which apply to each call in every case. Calls must not share work at the same
// time.
func (s *Store) ReadWithin(ctx context.Context, id packfile.ID, max int, work *int64) (packfile.Type, []byte, error) {
	t, d, err := s.read(ctx, id, max, work)
	return t, d, s.mapClosed(err)
}

func (s *Store) read(ctx context.Context, id packfile.ID, max int, work *int64) (packfile.Type, []byte, error) {
	if max < 0 {
		return 0, nil, errors.New("odb: negative max")
	}
	if s.closed.Load() {
		return 0, nil, ErrClosed
	}
	if max > s.lim.MaxObjectBytes {
		max = s.lim.MaxObjectBytes
	}
	l := &lease{}
	defer l.release()
	t, d, ok, err := s.lookupRead(ctx, l, id, max, work)
	if ok || !retry(err) {
		return t, d, err
	}
	for n := 0; ; n++ {
		if err := s.missRescan(ctx, l); err != nil {
			return 0, nil, err
		}
		l.gone = false
		t, d, ok, err = s.lookupRead(ctx, l, id, max, work)
		if ok || !l.gone || !retry(err) {
			break
		}
		if n == maxMoves {
			return 0, nil, moving(id)
		}
	}
	if err != nil || ok {
		return t, d, err
	}
	if err := s.checkAbsent(); err != nil {
		return 0, nil, err
	}
	return 0, nil, wrapf(packfile.ErrNotFound, "%s", id)
}

func (s *Store) lookupRead(ctx context.Context, l *lease, id packfile.ID, max int, work *int64) (packfile.Type, []byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, false, err
	}
	b := &budget{left: s.lim.MaxInflateBytes, work: s.lim.MaxDeltaWork, shared: work}
	if p, off, ok := s.findPacked(l, id); ok {
		t, d, err := s.readPacked(ctx, l, p, off, max, b)
		if err != nil {
			return 0, nil, false, err
		}
		if !s.lim.TrustPackIndex {
			got, err := hashObject(t, d)
			if err != nil {
				return 0, nil, false, err
			}
			if got != id {
				return 0, nil, false, corrupt("packed object %s hashes to %s", id, got)
			}
		}
		return t, d, true, nil
	}
	return s.readLoose(ctx, id, max, b, false)
}
