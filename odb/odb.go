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
//     ignored (they are for the HTTP fetcher);
//   - idx version 1: refused (ErrUnsupported);
//   - SHA-256 repositories (extensions.objectFormat other than sha1 in the
//     repository config): Open refuses;
//   - multi-pack-index, commit-graph, bitmaps, reverse indexes, promisor
//     packs: ignored, they are accelerations and every pack keeps its own idx;
//   - the idx checksum and the pack checksum are not verified at Open (git does
//     not either); Limits.VerifyPacked recomputes each packed object's SHA-1
//     instead.
package odb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-vcs/gitproto/packfile"
)

// ErrUnsupported: the repository uses a feature this store does not read.
var ErrUnsupported = errors.New("odb: unsupported repository feature")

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
	// MaxInflateBytes bounds the bytes one call inflates or reconstructs over
	// a whole delta chain (default 4 x MaxObjectBytes).
	MaxInflateBytes int64
	// MaxDeltaDepth bounds a delta chain (default 1000; git's own maximum
	// pack depth is 4095, its default 50).
	MaxDeltaDepth int
	// MaxIdxBytes bounds one pack index, which is held in memory (default 1 GiB).
	MaxIdxBytes int64
	// MaxPacks bounds the packs held open (default 1024).
	MaxPacks int
	// VerifyPacked recomputes the SHA-1 of each packed object Read returns
	// and refuses a mismatch. Loose objects are always verified.
	VerifyPacked bool
}

func (l Limits) withDefaults() (Limits, error) {
	if l.MaxObjectBytes < 0 || l.MaxInflateBytes < 0 || l.MaxDeltaDepth < 0 || l.MaxIdxBytes < 0 || l.MaxPacks < 0 {
		return l, errors.New("odb: negative limit")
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
	if l.MaxDeltaDepth == 0 {
		l.MaxDeltaDepth = 1000
	}
	if l.MaxIdxBytes == 0 {
		l.MaxIdxBytes = 1 << 30
	}
	if l.MaxPacks == 0 {
		l.MaxPacks = 1024
	}
	return l, nil
}

// Store is an object store over one objects directory. It is safe for
// concurrent use.
type Store struct {
	dir string
	lim Limits

	mu    sync.Mutex // serializes rescans
	seen  map[string]bool
	gen   atomic.Uint64 // completed rescans
	packs atomic.Pointer[[]*pack]
}

var _ packfile.Store = (*Store)(nil)

// Open opens the objects directory (".git/objects"). It loads every pack index
// present, validating each completely.
func Open(objectsDir string, lim Limits) (*Store, error) {
	lim, err := lim.withDefaults()
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(objectsDir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("odb: %s is not a directory", objectsDir)
	}
	if err := checkFormat(objectsDir); err != nil {
		return nil, err
	}
	s := &Store{dir: objectsDir, lim: lim, seen: map[string]bool{}}
	empty := []*pack{}
	s.packs.Store(&empty)
	if _, err := s.rescan(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the pack files. Calls in flight may fail.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for _, p := range *s.packs.Load() {
		if err := p.f.Close(); err != nil && first == nil {
			first = err
		}
	}
	empty := []*pack{}
	s.packs.Store(&empty)
	s.seen = map[string]bool{}
	return first
}

const maxSmallFile = 1 << 20

func readSmall(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSmallFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxSmallFile {
		return nil, wrapf(packfile.ErrLimit, "%s is larger than %d bytes", path, maxSmallFile)
	}
	return b, nil
}

// checkFormat refuses alternates and a non-SHA-1 object format.
func checkFormat(objectsDir string) error {
	alt, err := readSmall(filepath.Join(objectsDir, "info", "alternates"))
	switch {
	case err == nil:
		for _, l := range strings.Split(string(alt), "\n") {
			if l = strings.TrimSpace(l); l != "" && l[0] != '#' {
				return wrapf(ErrUnsupported, "objects/info/alternates lists %q: alternates are not read", l)
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	cfg, err := readSmall(filepath.Join(filepath.Dir(filepath.Clean(objectsDir)), "config"))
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

// rescan loads the packs that appeared in objects/pack since the last scan
// (git's reprepare_packed_git) and reports whether it added any. A pack that
// is malformed fails the scan, and is retried by the next one: a store never
// answers "absent" because it skipped a pack it could not read.
func (s *Store) rescan() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.gen.Add(1)
	dir := filepath.Join(s.dir, "pack")
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if n := e.Name(); strings.HasPrefix(n, "pack-") && strings.HasSuffix(n, ".idx") && !s.seen[n] {
			names = append(names, strings.TrimSuffix(n, ".idx"))
		}
	}
	sort.Strings(names)
	cur := *s.packs.Load()
	added := false
	for _, base := range names {
		if _, err := os.Stat(filepath.Join(dir, base+".pack")); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // git installs the pack before its idx; a lone idx is not a pack yet
			}
			return added, err
		}
		if len(cur) >= s.lim.MaxPacks {
			return added, limitf("more than %d packs", s.lim.MaxPacks)
		}
		p, err := s.openPack(filepath.Join(dir, base))
		if err != nil {
			return added, err
		}
		next := append(append([]*pack(nil), cur...), p)
		s.packs.Store(&next)
		cur = next
		s.seen[base+".idx"] = true
		added = true
	}
	return added, nil
}

func (s *Store) openPack(base string) (*pack, error) {
	pf, err := sys.open(base + ".pack")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			pf.Close()
		}
	}()
	fi, err := sys.stat(pf)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(base)
	if !fi.Mode().IsRegular() || fi.Size() < packHeader+packTrailer {
		return nil, corrupt("pack %s is not a regular file of at least %d bytes", name, packHeader+packTrailer)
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

	xf, err := sys.open(base + ".idx")
	if err != nil {
		return nil, err
	}
	defer xf.Close()
	xi, err := sys.stat(xf)
	if err != nil {
		return nil, err
	}
	if !xi.Mode().IsRegular() {
		return nil, corrupt("idx of pack %s is not a regular file", name)
	}
	if xi.Size() > s.lim.MaxIdxBytes {
		return nil, limitf("idx of pack %s is %d bytes, bound is %d", name, xi.Size(), s.lim.MaxIdxBytes)
	}
	data, err := sys.readAll(io.LimitReader(xf, s.lim.MaxIdxBytes+1))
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
	return &pack{name: name, f: pf, size: fi.Size(), idx: x}, nil
}

func (s *Store) findPacked(id packfile.ID) (*pack, int64, bool) {
	for _, p := range *s.packs.Load() {
		if i, ok := p.idx.lookup(id); ok {
			return p, p.idx.offset(i), true
		}
	}
	return nil, 0, false
}

// Type implements packfile.Store.
func (s *Store) Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	gen := s.gen.Load()
	t, ok, err := s.lookupType(ctx, id)
	if err != nil || ok {
		return t, ok, err
	}
	if _, err := s.rescanIf(gen); err != nil {
		return 0, false, err
	}
	return s.lookupType(ctx, id)
}

func (s *Store) lookupType(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if p, off, ok := s.findPacked(id); ok {
		t, err := s.typeOfPacked(ctx, p, off)
		return t, err == nil, err
	}
	t, _, ok, err := s.readLoose(ctx, id, 0, nil, true)
	return t, ok && err == nil, err
}

// rescanIf rescans unless another call finished a rescan since gen was read:
// concurrent misses share one directory scan.
func (s *Store) rescanIf(gen uint64) (bool, error) {
	if s.gen.Load() != gen {
		return true, nil
	}
	return s.rescan()
}

// Read implements packfile.Store. max is clamped to Limits.MaxObjectBytes. A
// missing object wraps packfile.ErrNotFound. A miss rescans objects/pack once,
// so packs installed after Open (by a gc, a push) are found.
func (s *Store) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	if max < 0 {
		return 0, nil, errors.New("odb: negative max")
	}
	if max > s.lim.MaxObjectBytes {
		max = s.lim.MaxObjectBytes
	}
	gen := s.gen.Load()
	t, d, ok, err := s.lookupRead(ctx, id, max)
	if err != nil || ok {
		return t, d, err
	}
	if _, err := s.rescanIf(gen); err != nil {
		return 0, nil, err
	}
	t, d, ok, err = s.lookupRead(ctx, id, max)
	if err != nil || ok {
		return t, d, err
	}
	return 0, nil, wrapf(packfile.ErrNotFound, "%s", id)
}

func (s *Store) lookupRead(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, false, err
	}
	b := &budget{left: s.lim.MaxInflateBytes}
	if p, off, ok := s.findPacked(id); ok {
		t, d, err := s.readPacked(ctx, p, off, max, b)
		if err != nil {
			return 0, nil, false, err
		}
		if s.lim.VerifyPacked {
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
