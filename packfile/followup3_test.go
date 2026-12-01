package packfile

// Follow-up to the reviews of #21 (the idx in the quarantine) and #13 (the
// connectivity check): each test names the finding it holds.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"unsafe"
)

// ---- #21 ------------------------------------------------------------------

func tinyBlobsPack(n int) []byte {
	objs := make([]pobj, n)
	for i := range objs {
		objs[i] = pobj{typ: 3, data: []byte{byte(i), byte(i >> 8)}}
	}
	return fastPack(objs)
}

// A pack that fits MaxPackBytes is not refused for the size of its idx, whatever
// MaxPackBytes: the idx is bounded by the object count, not by the pack (a
// 46-byte pack has an idx of 1100 bytes), and the automatic quarantine bound
// has room for it.
func TestAutoQuarantineAcceptsAPackThatFitsMaxPackBytes(t *testing.T) {
	for _, n := range []int{1, 20000} {
		pack := tinyBlobsPack(n)
		lim := Limits{MaxPackBytes: int64(len(pack))}
		res, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim)
		if err != nil {
			t.Fatalf("%d objects, a pack of %d bytes = MaxPackBytes, quarantine automatic (idx %d): %v",
				n, len(pack), idxFileSize(int64(n), 0), err)
		}
		if got := lim.withDefaults().MaxQuarantineBytes; got < int64(len(pack))+idxFileSize(int64(res.Objects), 0) {
			t.Errorf("%d objects: the automatic cap %d is under pack + idx", n, got)
		}
	}
}

// The formula of the automatic quarantine cap, value by value: twice
// MaxPackBytes, plus the idx of min(twice MaxObjects, twice MaxPackBytes / 9)
// objects (8 + 1024 + 28 per object + 8 per offset past 2 GiB + 40), saturating.
func TestAutoQuarantineCapFormula(t *testing.T) {
	const gib = int64(1) << 30
	for _, c := range []struct {
		name string
		l    Limits
		want int64
	}{
		{"small pack, no large offset", Limits{MaxObjects: 10, MaxPackBytes: 100}, 200 + 8 + 1024 + 20*28 + 40},
		{"pack of 1 GiB: twice is 2 GiB, no offset past it", Limits{MaxObjects: 1000, MaxPackBytes: gib}, 2*gib + 8 + 1024 + 2000*28 + 40},
		{"4 GiB: every object may be past 2 GiB", Limits{MaxObjects: 1000, MaxPackBytes: 4 * gib}, 8*gib + 8 + 1024 + 2000*28 + 2000*8 + 40},
		{"4 GiB, MaxObjects the smaller bound: every object may be past 2 GiB", Limits{MaxObjects: 1 << 28, MaxPackBytes: 4 * gib}, 8*gib + 8 + 1024 + (1<<29)*28 + (1<<29)*8 + 40},
		{"MaxObjects above what the pack can hold: 2 * MaxPackBytes / 9 objects", Limits{MaxObjects: 1 << 29, MaxPackBytes: 4 * gib}, 8*gib + 8 + 1024 + (8*gib/9)*28 + (6*gib/9)*8 + 40},
		{"a thin pack of 116 bytes: 25 objects of idx, not MaxObjects", Limits{MaxPackBytes: 116}, 232 + 8 + 1024 + 25*28 + 40},
	} {
		if got := c.l.withDefaults().MaxQuarantineBytes; got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	// Saturates instead of wrapping.
	if got := (Limits{MaxPackBytes: math.MaxInt64}).withDefaults().MaxQuarantineBytes; got != math.MaxInt64 {
		t.Errorf("MaxPackBytes MaxInt64: cap %d", got)
	}
	// A limit the caller set is the caller's.
	if got := (Limits{MaxQuarantineBytes: 77}).withDefaults().MaxQuarantineBytes; got != 77 {
		t.Errorf("explicit limit moved to %d", got)
	}
}

// Offsets of 2 GiB and more, without a 2 GiB pack: the idx lays them out in the
// 8-byte table (gitformat-pack), the boundary being exact, and is as large as
// idxFileSize says.
func TestIdxLargeOffsetsOnASyntheticTable(t *testing.T) {
	offs := []int64{12, 1<<31 - 1, 1 << 31, 1<<31 + 7, 1 << 33}
	ents := make([]entry, len(offs))
	order := make([]int32, len(offs))
	for i, off := range offs {
		ents[i] = entry{off: off, crc: 0xC0DE0000 + uint32(i)}
		ents[i].id[0] = byte(10 * (len(offs) - i)) // sorted order is the reverse
		order[len(offs)-1-i] = int32(i)
	}
	if got := countBig(ents); got != 3 {
		t.Fatalf("countBig %d, want 3 (2 GiB itself is large, 2 GiB - 1 is not)", got)
	}
	var pack ID
	pack[0] = 0xAB
	idx := buildIdx(ents, order, pack)
	if want := idxFileSize(5, 3); int64(len(idx)) != want {
		t.Fatalf("idx of %d bytes, want %d", len(idx), want)
	}
	if want := idxFileSize(5, 3) + 3*8; idxSize(5, 3) != want {
		t.Errorf("idxSize %d, want %d (the file and the table of offsets held in memory)", idxSize(5, 3), want)
	}
	offTab := 8 + 1024 + 5*(20+4)
	bigTab := offTab + 5*4
	var nbig uint32
	for k, i := range order {
		v := binary.BigEndian.Uint32(idx[offTab+4*k:])
		off := offs[i]
		if off < 1<<31 {
			if v != uint32(off) {
				t.Errorf("entry %d: offset field %#x, want %#x", k, v, off)
			}
			continue
		}
		if v != 1<<31|nbig {
			t.Errorf("entry %d: offset field %#x, want the index %d into the large table", k, v, nbig)
		}
		if got := binary.BigEndian.Uint64(idx[bigTab+8*int(nbig):]); got != uint64(off) {
			t.Errorf("entry %d: large offset %d, want %d", k, got, off)
		}
		nbig++
	}
	if !bytes.Equal(idx[len(idx)-40:len(idx)-20], pack[:]) {
		t.Errorf("the pack checksum is not in the trailer")
	}
}

// syncFile records the idx's fsync, and can fail it.
type syncFile struct {
	packFile
	calls *int
	fail  error
}

func (f syncFile) Sync() error {
	*f.calls++
	if f.fail != nil {
		return f.fail
	}
	return f.packFile.Sync()
}

// The idx is fsynced before it is renamed into place, and a failed fsync leaves
// neither file behind.
func TestIdxIsSynced(t *testing.T) {
	old := openTemp
	defer func() { openTemp = old }()
	var calls int
	var fail error
	openTemp = func(dir, pattern string) (packFile, error) {
		f, err := old(dir, pattern)
		if err != nil || pattern != "tmp-idx-*" {
			return f, err
		}
		return syncFile{f, &calls, fail}, nil
	}
	dir := t.TempDir()
	res, err := Index(context.Background(), bytes.NewReader(tinyBlobsPack(50)), dir, nil, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("the idx was fsynced %d times, want 1", calls)
	}
	if _, err := os.Stat(res.IdxPath); err != nil {
		t.Fatal(err)
	}
	calls, fail = 0, errors.New("fsync: input/output error")
	dir = t.TempDir()
	res, err = Index(context.Background(), bytes.NewReader(tinyBlobsPack(50)), dir, nil, Limits{})
	if res != nil || !errors.Is(err, fail) {
		t.Fatalf("a failed fsync of the idx: result %v, err %v", res != nil, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("the failed fsync left %d files behind", len(ents))
	}
}

// ---- #13 ------------------------------------------------------------------

// allBlobs holds every object, as a blob, and allocates nothing.
type allBlobs struct{}

func (allBlobs) Type(context.Context, ID) (Type, bool, error) { return Blob, true, nil }
func (allBlobs) Read(context.Context, ID, int) (Type, []byte, error) {
	return 0, nil, ErrNotFound
}

func distinctTree(n int) []byte {
	var tree []byte
	for i := 0; i < n; i++ {
		var id ID
		id[0], id[1], id[2], id[3] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i)
		id[19] = 1
		tree = append(tree, tent("100644", fmt.Sprintf("%08d", i), id)...)
	}
	return tree
}

// CheckConnectivity's table of store answers is charged at what it costs: the
// total allocated while it grows and what the finished table retains are both
// within the charge, which is given back when the check returns.
func TestConnectivityChargeCoversItsStoreTable(t *testing.T) {
	for _, n := range []int{1000, 7000, 30_000, 60_000, 120_000, 200_000} {
		res := mustIndex(t, buildPack(pobj{typ: 2, data: distinctTree(n)}), nil, Limits{})
		b := res.ix.b
		var charge int64
		b.watch = func(_, n int64) { charge += n }
		live := b.live
		var before, after runtime.MemStats
		runtime.GC()
		old := debug.SetGCPercent(-1)
		runtime.ReadMemStats(&before)
		err := CheckConnectivity(context.Background(), res, allBlobs{}, nil)
		runtime.ReadMemStats(&after)
		debug.SetGCPercent(old)
		b.watch = nil
		if err != nil {
			t.Fatal(err)
		}
		if b.live != live {
			t.Errorf("%d answers: live %d before, %d after: not given back", n, live, b.live)
		}
		if want := int64(n) * seenEntryBytes; charge != want {
			t.Errorf("%d answers: charged %d, want %d (seenEntryBytes per answer)", n, charge, want)
		}
		total := int64(after.TotalAlloc - before.TotalAlloc)
		if total > charge {
			t.Errorf("%d answers: %d bytes allocated in total, %d charged", n, total, charge)
		}
		// What the finished table holds, once collected: the same map, grown the
		// same way.
		runtime.GC()
		runtime.ReadMemStats(&before)
		m := map[ID]Type{}
		for i := 0; i < n; i++ {
			var id ID
			id[0], id[1], id[2], id[3] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i)
			id[19] = 1
			m[id] = Blob
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
		runtime.KeepAlive(m)
		if retained > charge {
			t.Errorf("%d answers: the finished table retains %d bytes, %d charged", n, retained, charge)
		}
		t.Logf("%d answers: charged %d (%.1f B each), allocated %d (%.1f B each), retained %d (%.1f B each)",
			n, charge, float64(charge)/float64(n), total, float64(total)/float64(n), retained, float64(retained)/float64(n))
	}
}

// Nothing is charged for what the pack itself answers, nor for an absent id
// (the check ends on it).
func TestConnectivityChargesOnlyStoreAnswers(t *testing.T) {
	pack, tip := chainPack(20)
	res := mustIndex(t, pack, nil, Limits{})
	b := res.ix.b
	var charge int64
	b.watch = func(_, n int64) { charge += n }
	defer func() { b.watch = nil }()
	if err := CheckConnectivity(context.Background(), res, mapStore{}, []Tip{{ID: tip, Want: Commit}}); err != nil {
		t.Fatal(err)
	}
	if charge != 0 {
		t.Errorf("a push the pack answers in full was charged %d bytes", charge)
	}
	err := CheckConnectivity(context.Background(), res, mapStore{}, []Tip{{ID: ID{7}}})
	if !errors.Is(err, ErrNotConnected) || charge != 0 {
		t.Errorf("absent tip: %v, charged %d", err, charge)
	}
}

// The store's answers are charged to the push's budget as they are kept: a
// budget that cannot hold them refuses the check, with nothing left charged.
func TestConnectivityStoreAnswersAreRefusedByTheBudget(t *testing.T) {
	res := mustIndex(t, buildPack(pobj{typ: 2, data: distinctTree(100)}), nil, Limits{})
	b := res.ix.b
	live := b.live
	b.maxLive = live + 50*seenEntryBytes
	err := CheckConnectivity(context.Background(), res, allBlobs{}, nil)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("100 answers under room for 50: %v", err)
	}
	if b.live != live {
		t.Errorf("live %d before, %d after the refusal", live, b.live)
	}
	b.maxLive = live + 100*seenEntryBytes
	if err := CheckConnectivity(context.Background(), res, allBlobs{}, nil); err != nil {
		t.Errorf("room for exactly 100 answers: %v", err)
	}
}

// The periodic polls of the deadline in the loops over the tips (every 1024)
// and over the links (every 4096): the number of times the check asks, and a
// cancellation at each of them in turn.
func TestConnectivityPollsTheDeadlineInItsLoops(t *testing.T) {
	const nTips, nLinks = 2049, 8193
	tree := distinctTree(nLinks)
	idTree := hashObject(Tree, tree)
	res := mustIndex(t, buildPack(pobj{typ: 2, data: tree}), nil, Limits{})
	if len(res.Links) != nLinks {
		t.Fatalf("%d links, want %d", len(res.Links), nLinks)
	}
	tips := make([]Tip, nTips)
	for i := range tips {
		tips[i] = Tip{ID: idTree, Want: Tree}
	}
	ctx := context.Background()
	run := func() error { return CheckConnectivity(ctx, res, allBlobs{}, tips) }
	count := &flakyCtx{Context: ctx}
	res.ix.hooks = &testHooks{alive: count.Err}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	// One at the start and one at the end, 3 in the tips loop (0, 1024, 2048),
	// 3 in the links loop (0, 4096, 8192).
	if want := 2 + 3 + 3; count.calls != want {
		t.Fatalf("the check asked %d times, want %d", count.calls, want)
	}
	for k := 1; k <= count.calls; k++ {
		c := &flakyCtx{Context: ctx, k: k}
		res.ix.hooks = &testHooks{alive: c.Err}
		if err := run(); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled at ask %d of %d: %v", k, count.calls, err)
		}
	}
}

// DOCUMENTED DIVERGENCE from git (README, Connectivity): an object of the store
// that no ref reaches and whose closure is incomplete. git walks from the new
// tip until it meets what the refs reach (`--not --all`) and finds the hole;
// CheckConnectivity stops at "the store holds it", the Store invariant.
func TestConnectivityTrustsADanglingStoreObject(t *testing.T) {
	hole := commitOf(blobID([]byte("a tree that is nowhere")))
	st := mapStore{}
	idHole := st.add(Commit, hole)
	child := commitOf(hashObject(Tree, nil), idHole)
	tip := hashObject(Commit, child)
	pack := buildPack(pobj{typ: 2}, pobj{typ: 1, data: child})

	res := mustIndex(t, pack, st, Limits{})
	if err := CheckConnectivity(context.Background(), res, st, []Tip{{ID: tip, Want: Commit}}); err != nil {
		t.Errorf("the documented behaviour is to accept it: %v", err)
	}
	// With the dangling commit's tree in the store the invariant holds, and so
	// does the push: the difference is the one the README names.
	st.add(Tree, nil)
	if err := CheckConnectivity(context.Background(), res, st, []Tip{{ID: tip, Want: Commit}}); err != nil {
		t.Errorf("closure present: %v", err)
	}

	// The oracle: git refuses the same push ("bad tree object").
	needGit(t)
	recv := filepath.Join(t.TempDir(), "recv.git")
	gitCmd(t, "", nil, "init", "-q", "--bare", recv)
	gitCmd(t, recv, hole, "hash-object", "-t", "commit", "-w", "--stdin")
	run := func(stdin []byte, args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = recv
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		cmd.Stdin = bytes.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := run(pack, "index-pack", "--stdin", "--fix-thin"); err != nil {
		t.Fatal(err)
	}
	if err := run(nil, "rev-list", "--objects", "--quiet", tip.String(), "--not", "--all"); err == nil {
		t.Error("git accepted: the scenario does not show the divergence the README names")
	}
}

// ---- Link.From (#13, finding 8) -------------------------------------------

// A Link holds its referrer since Index sets From: 41 bytes, where it was 21.
// MaxLinks bounds the count, so what it costs in bytes moved: a table at the
// default MaxLinks (4 Mi links) is 164 MiB, and 246 MiB at its peak while it
// doubles (the old array is still charged); growTo charges both, and the peak
// stays within half of the default MaxLiveBytes, which the rest of the push's
// tables share.
func TestLinkSizeAndTheDefaultBound(t *testing.T) {
	if got := unsafe.Sizeof(Link{}); got != 41 || linkBytes != 41 {
		t.Fatalf("a Link is %d bytes (linkBytes %d), the charge and MaxLinks were set for 41", got, linkBytes)
	}
	var peak, old int64
	for c := int64(16); ; c *= 2 {
		peak = max(peak, (old+c)*linkBytes)
		old = c
		if c >= int64(DefaultLimits.MaxLinks) {
			break
		}
	}
	if peak > DefaultLimits.MaxLiveBytes/2 {
		t.Errorf("the links table peaks at %d bytes charged, over half of MaxLiveBytes %d", peak, DefaultLimits.MaxLiveBytes)
	}
	// The same, through growTo itself, on a table too small to matter: the old
	// array is released and the new one is charged whole.
	b := &budget{maxLive: 1 << 30, maxInfl: 1 << 30, maxDisk: 1 << 30}
	var links []Link
	var err error
	for i := 0; i < 100; i++ {
		if links, err = growTo(b, links, len(links)+1); err != nil {
			t.Fatal(err)
		}
		links = append(links, Link{})
		if b.live != int64(cap(links))*linkBytes {
			t.Fatalf("after %d links: %d bytes live for a capacity of %d", i+1, b.live, cap(links))
		}
	}
}
