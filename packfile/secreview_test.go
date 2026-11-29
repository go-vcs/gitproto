package packfile

// Regression tests for the findings of the security review of the pull
// request: each one was reproduced against the first version of the code.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"os/exec"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// A REF_DELTA whose base is an in-pack delta of a thin base is accepted (git
// accepts it).
func TestThinRefDeltaOnInPackDelta(t *testing.T) {
	a := []byte("AAAA thin base that lives in the store")
	b := []byte("BBBB first delta result")
	c := []byte("CCCC second delta result")
	st := mapStore{}
	aid := st.add(Blob, a)
	pack := buildPack(
		pobj{typ: typeRefDelta, ref: aid, data: insertDelta(len(a), b)},
		pobj{typ: typeRefDelta, ref: blobID(b), data: insertDelta(len(b), c)},
	)
	res, _, err := index(t, pack, st, Limits{})
	if err != nil {
		t.Fatalf("a valid thin pack was refused: %v", err)
	}
	if !res.Has(blobID(c)) || !res.Has(blobID(b)) || res.Appended != 1 {
		t.Fatalf("objects: has c %v, has b %v, appended %d", res.Has(blobID(c)), res.Has(blobID(b)), res.Appended)
	}
	if _, err := exec.LookPath("git"); err == nil {
		dir := t.TempDir()
		gitCmd(t, dir, nil, "init", "-q", "--bare", ".")
		gitCmd(t, dir, a, "hash-object", "-w", "--stdin")
		gitCmd(t, dir, pack, "index-pack", "--fix-thin", "--strict", "--stdin")
	}
	// Still refused when the base is nowhere.
	if _, _, err := index(t, pack, mapStore{}, Limits{}); !errors.Is(err, ErrMissingBase) {
		t.Fatalf("missing base: %v", err)
	}
	if _, _, err := index(t, pack, nil, Limits{}); !errors.Is(err, ErrMissingBase) {
		t.Fatalf("no store: %v", err)
	}
}

// Limits.Timeout and the context interrupt a read of the source that blocks.
func TestTimeoutInterruptsBlockedRead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write(packHeader(1)) // then silence
	start := time.Now()
	_, err := Index(context.Background(), pr, t.TempDir(), nil, Limits{Timeout: 100 * time.Millisecond})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v, want ErrLimit", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("returned after %v, the timeout is 100ms", el)
	}
}

func TestCancelInterruptsBlockedRead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write(packHeader(1))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := Index(ctx, pr, t.TempDir(), nil, Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("returned after %v", el)
	}
}

type deadlineSource struct {
	io.Reader
	set   atomic.Int64
	reset atomic.Int64
}

func (d *deadlineSource) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		d.reset.Add(1)
	} else {
		d.set.Add(1)
	}
	return nil
}

// A source with a read deadline is given the context's, and released from it.
func TestSourceReadDeadline(t *testing.T) {
	src := &deadlineSource{Reader: bytes.NewReader(buildPack(pobj{typ: 3, data: []byte("x")}))}
	_, err := Index(context.Background(), src, t.TempDir(), nil, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if src.set.Load() != 1 || src.reset.Load() != 1 {
		t.Fatalf("deadline set %d, reset %d", src.set.Load(), src.reset.Load())
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestCtxReaderErrors(t *testing.T) {
	boom := errors.New("boom")
	r := &ctxReader{ctx: context.Background(), r: errReader{boom}}
	if n, err := r.Read(make([]byte, 4)); n != 0 || err != boom {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if n, err := r.Read(nil); n != 0 || err != nil {
		t.Fatalf("empty read: n=%d err=%v", n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r = &ctxReader{ctx: ctx, r: bytes.NewReader([]byte("abc"))}
	if _, err := r.Read(make([]byte, 4)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	// A read that fails once the context has ended reports the context.
	ctx2, cancel2 := context.WithCancel(context.Background())
	r = &ctxReader{ctx: ctx2, r: readerFunc(func([]byte) (int, error) { cancel2(); return 0, boom })}
	if _, err := r.Read(make([]byte, 4)); !errors.Is(err, context.Canceled) {
		t.Fatalf("failed read after cancel: %v", err)
	}
	// EOF is passed through with its bytes.
	r = &ctxReader{ctx: context.Background(), r: bytes.NewReader([]byte("abc"))}
	p := make([]byte, 8)
	if n, err := r.Read(p); n != 3 || err != nil || string(p[:3]) != "abc" {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if n, err := r.Read(p); n != 0 || err != io.EOF {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

// An ended context never reaches the source, and a source error that arrives
// with the end of the context is reported as the context's, every time.
func TestCtxReaderEndedContext(t *testing.T) {
	var calls atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &ctxReader{ctx: ctx, r: readerFunc(func([]byte) (int, error) { calls.Add(1); return 0, io.EOF })}
	for i := 0; i < 20; i++ {
		if _, err := r.Read(make([]byte, 4)); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	}
	time.Sleep(10 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("the source was read %d times after the context ended", calls.Load())
	}
	boom := errors.New("boom")
	for i := 0; i < 50; i++ {
		ctx2, cancel2 := context.WithCancel(context.Background())
		r := &ctxReader{ctx: ctx2, r: readerFunc(func([]byte) (int, error) { cancel2(); return 0, boom })}
		if _, err := r.Read(make([]byte, 4)); !errors.Is(err, context.Canceled) {
			t.Fatalf("round %d: %v", i, err)
		}
	}
}

// ErrCollision is what a detected collision attack becomes.
type collidingHash struct{ hash.Hash }

func (collidingHash) CollisionResistantSum([]byte) ([]byte, bool) { return make([]byte, 20), true }

func TestObjectIDCollision(t *testing.T) {
	if _, err := objectID(collidingHash{sha1.New()}); !errors.Is(err, ErrCollision) {
		t.Fatalf("err = %v", err)
	}
}

// A store that fails because the context ended reports the context.
type cancelingStore struct {
	mapStore
	cancel     func()
	onType     bool
	typeCalled bool
}

func (c *cancelingStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	if c.onType {
		c.cancel()
		return 0, false, errBoom
	}
	return c.mapStore.Type(ctx, id)
}

func (c *cancelingStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	c.cancel()
	return 0, nil, errBoom
}

func TestStoreFailureAfterContextEnds(t *testing.T) {
	data := []byte("already stored")
	pack := buildPack(pobj{typ: 3, data: data})
	for _, onType := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		st := &cancelingStore{mapStore: mapStore{}, cancel: cancel, onType: onType}
		st.add(Blob, data)
		_, err := Index(ctx, bytes.NewReader(pack), t.TempDir(), st, Limits{})
		if !errors.Is(err, context.Canceled) || errors.Is(err, errBoom) {
			t.Fatalf("onType %v: err = %v", onType, err)
		}
	}
}

// The context is checked between the store lookups, and the scratch buffer of
// a parsed object counts against MaxLiveBytes.
func TestStoreLoopChecksContext(t *testing.T) {
	pack := buildPack(pobj{typ: 3, data: []byte("one")}, pobj{typ: 3, data: []byte("two")})
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	st := &typeFunc{mapStore: mapStore{}, f: func() { calls++; cancel() }}
	_, err := Index(ctx, bytes.NewReader(pack), t.TempDir(), st, Limits{})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err = %v after %d lookups", err, calls)
	}
}

type typeFunc struct {
	mapStore
	f func()
}

func (s *typeFunc) Type(ctx context.Context, id ID) (Type, bool, error) {
	s.f()
	return s.mapStore.Type(ctx, id)
}

func TestScratchCountsAgainstLiveBound(t *testing.T) {
	pack := buildPack(pobj{typ: 2, data: bigTree(100)})
	if _, _, err := index(t, pack, nil, Limits{MaxLiveBytes: 2000}); !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := index(t, pack, nil, Limits{}); err != nil {
		t.Fatal(err)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func name4(i int) []byte {
	const al = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 4)
	for k := 3; k >= 0; k-- {
		b[k] = al[i%62]
		i /= 62
	}
	return b
}

func bigTree(n int) []byte {
	tree := make([]byte, 0, n*32)
	var id [20]byte
	for i := 0; i < n; i++ {
		tree = append(tree, "100644 "...)
		tree = append(tree, name4(i)...)
		tree = append(tree, 0)
		tree = append(tree, id[:]...)
	}
	return tree
}

// MaxLinks is enforced while the object is parsed: a tree that is mostly links
// does not build its link slice first.
func TestLinkBoundCheckedDuringTheParse(t *testing.T) {
	const n = 200_000
	pack := buildPack(pobj{typ: 2, data: bigTree(n)})
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	_, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, Limits{MaxLinks: 1})
	runtime.ReadMemStats(&m1)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v", err)
	}
	// The tree itself is 6.4 MB; the n links would be 8.8 MB more.
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > n*32+2<<20 {
		t.Fatalf("allocated %d MiB before refusing", alloc>>20)
	}
}

func TestParseObjectLinkBound(t *testing.T) {
	tree := bigTree(10)
	for _, c := range []struct {
		max  int
		fail bool
	}{{10, false}, {9, true}, {0, true}} {
		links, err := parseObject(Tree, tree, c.max)
		if c.fail != errors.Is(err, ErrLimit) || (!c.fail && len(links) != 10) {
			t.Fatalf("max %d: %d links, %v", c.max, len(links), err)
		}
	}
	var id ID
	commit := []byte("tree " + id.String() + "\nparent " + id.String() + "\nparent " + id.String() +
		"\nauthor A <a@b> 1 +0000\ncommitter A <a@b> 1 +0000\n\nm\n")
	for max, fail := range map[int]bool{3: false, 2: true, 1: true, 0: true} {
		_, err := parseObject(Commit, commit, max)
		if fail != errors.Is(err, ErrLimit) {
			t.Fatalf("commit max %d: %v", max, err)
		}
	}
	tag := []byte("object " + id.String() + "\ntype blob\ntag v\ntagger A <a@b> 1 +0000\n\nm\n")
	if _, err := parseObject(Tag, tag, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := parseObject(Tag, tag, 0); !errors.Is(err, ErrLimit) {
		t.Fatalf("tag max 0: %v", err)
	}
}

// What a pack costs in memory is bounded by MaxLiveBytes, scratch buffer and
// link table included. The limits keep the ratios of DefaultLimits at 1/8.
func TestPeakHeapWithinLiveBound(t *testing.T) {
	const obj = 16<<20 - 4096
	lim := Limits{MaxObjectBytes: 16 << 20, MaxLiveBytes: 64 << 20, MaxLinks: 4 << 20 / 8, MaxTotalBytes: 1 << 30}
	tree := bigTree(obj / 32)
	base := make([]byte, obj)
	mk := func(tag byte) []byte {
		d := append(varint(obj), varint(obj)...)
		d = append(d, 8, tag, tag, tag, tag, tag, tag, tag, tag)
		d = append(d, copyOp(8, obj-8)...)
		return d
	}
	pack := buildPack(
		pobj{typ: 3, data: base},
		pobj{typ: 2, data: tree},
		pobj{typ: typeOfsDelta, base: 0, data: mk(1)},
		pobj{typ: typeOfsDelta, base: 0, data: mk(2)},
		pobj{typ: typeOfsDelta, base: 2, data: mk(3)},
		pobj{typ: typeOfsDelta, base: 2, data: mk(4)},
		pobj{typ: typeOfsDelta, base: 4, data: mk(5)},
	)
	base, tree = nil, nil
	var peak atomic.Uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.GC() // what is left after a full collection is held, not garbage
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
		}
	}()
	_, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim)
	close(stop)
	<-sampled
	if errors.Is(err, ErrLimit) {
		return // refused: nothing was held beyond the bound
	}
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	p := peak.Load() - uint64(len(pack))
	if p > uint64(lim.MaxLiveBytes)*5/4 {
		t.Fatalf("held heap %d MiB, MaxLiveBytes %d MiB", p>>20, lim.MaxLiveBytes>>20)
	}
}

type spyStore struct {
	mapStore
	types, reads atomic.Int64
}

func (s *spyStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	s.types.Add(1)
	return s.mapStore.Type(ctx, id)
}

func (s *spyStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	s.reads.Add(1)
	return s.mapStore.Read(ctx, id, max)
}

// An object whose id the store holds is compared with the stored content, as
// git index-pack does; a store that returns other content is refused.
func TestObjectAlreadyInStoreIsCompared(t *testing.T) {
	st := &spyStore{mapStore: mapStore{}}
	st.add(Blob, []byte("already stored"))
	pack := buildPack(pobj{typ: 3, data: []byte("already stored")})
	if _, _, err := index(t, pack, st, Limits{}); err != nil {
		t.Fatal(err)
	}
	if st.types.Load() != 1 || st.reads.Load() != 1 {
		t.Fatalf("store asked Type %d times, Read %d times", st.types.Load(), st.reads.Load())
	}
	// Same id, different content.
	liar := mapStore{}
	liar[blobID([]byte("already stored"))] = struct {
		t Type
		b []byte
	}{Blob, []byte("something else")}
	if _, _, err := index(t, pack, liar, Limits{}); !errors.Is(err, ErrCollision) || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCollision", err)
	}
	// Same id, different type.
	liar[blobID([]byte("already stored"))] = struct {
		t Type
		b []byte
	}{Commit, []byte("already stored")}
	if _, _, err := index(t, pack, liar, Limits{}); !errors.Is(err, ErrCollision) {
		t.Fatalf("type: %v", err)
	}
	// A store that fails is not a collision.
	if _, _, err := index(t, pack, boomStore{}, Limits{}); !errors.Is(err, errBoom) {
		t.Fatalf("boom: %v", err)
	}
}

// The id of an object is SHA-1DC: equal to SHA-1 for ordinary data.
func TestObjectIDMatchesSHA1(t *testing.T) {
	for _, d := range [][]byte{nil, []byte("x"), bytes.Repeat([]byte("abc"), 100000)} {
		got, err := hashObjectCD(Blob, d)
		if err != nil || got != hashObject(Blob, d) {
			t.Fatalf("len %d: %v %v", len(d), got, err)
		}
	}
}

// A preset-dictionary zlib stream is the client's fault: ErrCorrupt.
func TestZlibDictionaryIsCorrupt(t *testing.T) {
	e := append(entryHeader(3, 1), 0x78, 0x20, 0xde, 0xad, 0xbe, 0xef, 0, 0, 0, 0)
	pack := withTrailer(append(packHeader(1), e...))
	if _, _, err := index(t, pack, nil, Limits{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
}

func TestIdxLargeOffsets(t *testing.T) {
	ents := []entry{
		{off: 12, id: ID{0x10}},
		{off: 1<<31 - 1, id: ID{0x20}},
		{off: 1 << 31, id: ID{0x30}},
		{off: 1<<33 + 5, id: ID{0x40}},
	}
	b := buildIdx(ents, []int{0, 1, 2, 3}, ID{})
	n := len(ents)
	if got := binary.BigEndian.Uint32(b[8+255*4:]); got != uint32(n) {
		t.Fatalf("fanout[255] = %d", got)
	}
	offs := b[8+1024+n*20+n*4:]
	want := []uint32{12, 1<<31 - 1, 1 << 31, 1<<31 | 1}
	for i, w := range want {
		if g := binary.BigEndian.Uint32(offs[i*4:]); g != w {
			t.Fatalf("offset[%d] = %#x, want %#x", i, g, w)
		}
	}
	big := offs[n*4:]
	if binary.BigEndian.Uint64(big) != 1<<31 || binary.BigEndian.Uint64(big[8:]) != 1<<33+5 {
		t.Fatal("64-bit table wrong")
	}
	if len(b) != 8+1024+n*28+2*8+40 {
		t.Fatalf("length %d", len(b))
	}
}

// HFS+ ignorable code points, spelled by number (they are invisible).
var (
	zwnj = string(rune(0x200c))
	lrm  = string(rune(0x200e))
	rlm  = string(rune(0x200f))
	lre  = string(rune(0x202a))
	rlo  = string(rune(0x202e))
	iss  = string(rune(0x206a))
	nads = string(rune(0x206f))
	bom  = string(rune(0xfeff))
)

// The names git fsck refuses in a tree (verify_path): ".git" in its NTFS and
// HFS+ spellings, and a symbolic link named ".gitmodules".
func TestDotGitSpellings(t *testing.T) {
	bad := []string{
		".git", ".GIT", ".Git", "git~1", "GIT~1", ".git ", ".git.", ".git. .", ".git:stream", "git~1 ",
		".g" + zwnj + "it", "." + lrm + "g" + rlm + "it", ".git" + bom, lre + ".git", "." + iss + "g" + nads + "it", ".G" + rlo + "IT",
	}
	for _, n := range bad {
		if !isDotGit(n) {
			t.Errorf("%q not recognised as .git", n)
		}
		if _, err := ParseObject(Tree, treeOf("100644", n)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("tree with %q: %v", n, err)
		}
	}
	for _, n := range []string{".gitignore", ".gitx", "git", "git~2", ".gi", "x.git", ".git/x", "a:b"} {
		if isDotGit(n) {
			t.Errorf("%q wrongly recognised as .git", n)
		}
	}
	mods := []string{".gitmodules", ".GITMODULES", "gitmod~1", "GITMOD~1", "gi7eba~1", ".gitmodules ", ".gitmodules:x", ".git" + zwnj + "modules"}
	for _, n := range mods {
		if !isDotGitmodules(n) {
			t.Errorf("%q not recognised as .gitmodules", n)
		}
		// As a regular file it is fine; as a symbolic link it is refused.
		if _, err := ParseObject(Tree, treeOf("100644", n)); err != nil {
			t.Errorf("file %q: %v", n, err)
		}
		if _, err := ParseObject(Tree, treeOf("120000", n)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("symlink %q: %v", n, err)
		}
	}
	for _, n := range []string{".gitmodule", ".gitmodules.bak", "gitmod~2", "gi7eba~2", ".gitmodulesx"} {
		if isDotGitmodules(n) {
			t.Errorf("%q wrongly recognised as .gitmodules", n)
		}
	}
	if isDotGit("\xff.git\xfe") || hfsFold("\xff") == "" {
		t.Error("invalid UTF-8 handled wrongly")
	}
}

func treeOf(mode, name string) []byte {
	b := append([]byte(mode+" "+name), 0)
	return append(b, make([]byte, 20)...)
}
