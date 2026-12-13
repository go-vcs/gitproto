package packfile

// Round 3 security review: regression tests for F1 to F7 (F4 is in
// ctxreader_test.go, F8 in detector_test.go).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func minTime(n int, f func()) time.Duration {
	best := time.Duration(1 << 62)
	for i := 0; i < n; i++ {
		s := time.Now()
		f()
		best = min(best, time.Since(s))
	}
	return best
}

// F1: a name of backslashes was rescanned for '/' after every backslash.
func TestBackslashNameIsLinear(t *testing.T) {
	parse := func(n int) time.Duration {
		d := dgTree("120000", strings.Repeat("\\", n))
		return minTime(5, func() { ParseObject(Tree, d) })
	}
	// A quadratic scan makes 400k cost 16 times 100k, every round. A scheduler
	// pause or a GC in one sample (34 ms against 2.8 ms on a loaded macOS
	// runner) can fake that ratio once, so the pair is measured again, up to
	// five rounds, and one linear-looking round is enough; the quadratic scan
	// fails all of them.
	var t100, t400 time.Duration
	for round := 0; round < 5; round++ {
		t100, t400 = parse(100_000), parse(400_000)
		t.Logf("round %d: 100k backslashes %v, 400k %v", round, t100, t400)
		if t400 <= 8*t100+10*time.Millisecond && t400 <= time.Second {
			return
		}
	}
	t.Fatalf("400k took %v against %v for 100k in every round: not linear", t400, t100)
}

type lateReader struct {
	io.Reader
	d    time.Duration
	done bool
}

func (s *lateReader) Read(p []byte) (int, error) {
	if !s.done {
		s.done = true
		time.Sleep(s.d)
	}
	return s.Reader.Read(p)
}

// F1: a call that overran Limits.Timeout is an error, not a success returned late.
func TestDeadlineOverrunIsAnError(t *testing.T) {
	pack := buildPack(pobj{typ: 3, data: []byte("hello")})
	hooks := &testHooks{inflate: func(r io.Reader) io.Reader { return &lateReader{Reader: r, d: 200 * time.Millisecond} }}
	_, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, Limits{Timeout: 50 * time.Millisecond}, hooks)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("a call that outlasted its Timeout: %v, want ErrLimit", err)
	}
}

// F1: what scan finds (the deadline, a refused charge) is returned.
func TestScanPropagatesDeadlineAndCharge(t *testing.T) {
	boom := errors.New("boom")
	s := &linkSink{alive: func() error { return boom }}
	if err := s.scan(scanSlice - 1); err != nil {
		t.Fatalf("below a slice: %v", err)
	}
	if err := s.scan(1); err != boom {
		t.Fatalf("at a slice: %v, want the deadline's error", err)
	}
	lim := Limits{MaxTotalBytes: scanSlice - 1}.withDefaults()
	s = &linkSink{b: newBudget(lim)}
	if err := s.scan(scanSlice); !errors.Is(err, ErrLimit) {
		t.Fatalf("name bytes over MaxTotalBytes: %v, want ErrLimit", err)
	}
}

// F2: ids chosen to fall in one window of the old 4-byte hash must not make
// insertions walk a cluster: the probes are counted, not timed.
func TestIDTableResistsClusteredIDs(t *testing.T) {
	const n = 100_000
	rng := rand.New(rand.NewSource(7))
	ents := make([]entry, n)
	for i := range ents {
		rng.Read(ents[i].id[:])
		ents[i].id[0], ents[i].id[1], ents[i].id[2] = 0, ents[i].id[1]&0x0f, ents[i].id[2]&^3
	}
	b := newBudget(Limits{}.withDefaults())
	var tab idTable
	for i := range ents {
		if _, err := tab.put(b, ents, int32(i)); err != nil {
			t.Fatal(err)
		}
	}
	if tab.probes > 32*n {
		t.Fatalf("%d probes for %d clustered ids: the table degrades into a list", tab.probes, n)
	}
	t.Logf("%d probes for %d ids", tab.probes, n)
}

// F3: git's verify_ordered: {a, a.b, a/} has a duplicate that is not adjacent.
func TestTreeDuplicateNotAdjacentIsRefused(t *testing.T) {
	id := string(bytes.Repeat([]byte{0xe6, 0x9d, 0xe2, 0x9b}, 5))
	tree := []byte("100644 a\x00" + id + "100644 a.b\x00" + id + "40000 a\x00" + id)
	if _, err := ParseObject(Tree, tree); err == nil {
		t.Fatal("tree {a, a.b, a/} accepted")
	}
}

// F3: our verdict on small random trees against `git fsck --strict`:
// duplicateEntries and treeNotSorted.
func TestTreeOrderMatchesGitFsck(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	pool := []string{"a", "a.b", "a-", "a.", "a0", "b", "a b", "ab"}
	rng := rand.New(rand.NewSource(11))
	repo := t.TempDir()
	if out, err := dgGit(t, repo, "", "init", "-q", "."); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	files := t.TempDir()
	var trees [][]byte
	var list strings.Builder
	for i := 0; i < 600; i++ {
		k := 2 + rng.Intn(4)
		type ent struct{ name, mode string }
		var es []ent
		for j := 0; j < k; j++ {
			m := "100644"
			if rng.Intn(2) == 0 {
				m = "40000"
			}
			es = append(es, ent{pool[rng.Intn(len(pool))], m})
		}
		if rng.Intn(3) > 0 { // sorted in git's order (dirs as name/), ties kept
			key := func(e ent) string {
				if e.mode == "40000" {
					return e.name + "/"
				}
				return e.name
			}
			sort.SliceStable(es, func(a, b int) bool { return key(es[a]) < key(es[b]) })
		}
		var b []byte
		for _, e := range es {
			b = append(b, dgTree(e.mode, e.name)...)
		}
		p := filepath.Join(files, "t"+strconv.Itoa(i))
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		trees = append(trees, b)
		list.WriteString(p + "\n")
	}
	out, err := dgGit(t, repo, list.String(), "hash-object", "-w", "-t", "tree", "--literally", "--stdin-paths")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	ids := strings.Fields(out)
	if len(ids) != len(trees) {
		t.Fatalf("%d ids for %d trees", len(ids), len(trees))
	}
	fsck, _ := dgGit(t, repo, "", "fsck", "--strict", "--no-dangling", "--no-progress")
	bad := map[string]bool{}
	for _, line := range strings.Split(fsck, "\n") {
		if !strings.Contains(line, "duplicateEntries") && !strings.Contains(line, "treeNotSorted") {
			continue
		}
		if i := strings.Index(line, " tree "); i >= 0 && len(line) >= i+46 {
			bad[line[i+6:i+46]] = true
		}
	}
	nbad := 0
	for i, tr := range trees {
		_, perr := ParseObject(Tree, tr)
		if bad[ids[i]] {
			nbad++
		}
		if bad[ids[i]] != (perr != nil) {
			t.Errorf("tree %q: git refuses=%v, we: %v", tr, bad[ids[i]], perr)
		}
	}
	if nbad == 0 || nbad == len(trees) {
		t.Fatalf("git refused %d of %d trees: the sample proves nothing", nbad, len(trees))
	}
}

func walkPack(t *testing.T) (pack []byte, lim Limits) {
	var p packBuilder
	b := p.blob(pattern(1<<20, 1))
	for k := 0; k < 8; k++ {
		p.ofs(b, tag(k, 16))
	}
	pack = fastPack(p.objs)
	gen := detRun(t, pack, nil, detGenLimits(Limits{}), false)
	if gen.err != nil {
		t.Fatal(gen.err)
	}
	return pack, Limits{MaxTotalBytes: gen.b.inflated, MaxLiveBytes: gen.b.peakLive}
}

// F5: a Walk draws on the push's budget: with MaxTotalBytes exactly what Index
// charged, the walks cannot deliver five more copies of the pack.
func TestWalkDrawsOnThePushBudget(t *testing.T) {
	pack, lim := walkPack(t)
	res, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	var werr error
	for i := 0; i < 5 && werr == nil; i++ {
		werr = res.Walk(context.Background(), func(_ ID, _ Type, d []byte) error { total += int64(len(d)); return nil })
	}
	if !errors.Is(werr, ErrLimit) {
		t.Fatalf("5 walks past an exhausted MaxTotalBytes: %v (delivered %d bytes), want ErrLimit", werr, total)
	}
}

// F5: a Walk runs under the push's deadline, and one at a time.
func TestWalkDeadlineAndBusy(t *testing.T) {
	pack, lim := walkPack(t)
	lim.MaxTotalBytes *= 10
	lim.MaxLiveBytes *= 10
	lim.Timeout = 2 * time.Second // Index must finish well inside it, even under -race and load
	res, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, lim)
	if err != nil {
		t.Fatal(err)
	}
	var inner error
	first := true
	err = res.Walk(context.Background(), func(ID, Type, []byte) error {
		if first {
			first = false
			inner = res.Walk(context.Background(), func(ID, Type, []byte) error { return nil })
			time.Sleep(2500 * time.Millisecond)
		}
		return nil
	})
	if !errors.Is(inner, ErrBusy) {
		t.Fatalf("a Walk inside a Walk: %v, want ErrBusy", inner)
	}
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("a Walk that outlasted the push's Timeout: %v, want ErrLimit", err)
	}
	if err := (&Result{}).Walk(context.Background(), nil); err == nil {
		t.Fatal("a Result not made by Index can Walk")
	}
}

func deltaChainPack(depth int) []byte {
	objs := []pobj{{typ: 3, data: []byte("AAAAAAAA")}}
	for i := 1; i <= depth; i++ {
		d := append(varint(8), varint(8)...)
		d = append(d, 4, byte(i), byte(i>>8), byte(i>>16), 'z')
		d = append(d, copyOp(4, 4)...)
		objs = append(objs, pobj{typ: typeOfsDelta, base: i - 1, data: d})
	}
	return fastPack(objs)
}

// F6: the resolver is iterative: a chain at the depth limit does not grow the
// goroutine's stack with its depth, and one past it is refused.
func TestDeepChainDoesNotGrowTheStack(t *testing.T) {
	const depth = 20_000
	pack := deltaChainPack(depth)
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base := m.StackInuse
	var peak uint64
	calls := 0
	hooks := &testHooks{alive: func() error {
		if calls++; calls%256 == 0 {
			runtime.ReadMemStats(&m)
			peak = max(peak, m.StackInuse)
		}
		return nil
	}}
	res, err := indexWith(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, Limits{MaxDeltaDepth: depth}, hooks)
	if err != nil {
		t.Fatal(err)
	}
	if res.Objects != depth+1 {
		t.Fatalf("%d objects", res.Objects)
	}
	if peak > base && peak-base > 4<<20 {
		t.Fatalf("stack grew by %d bytes for a chain of %d: the resolver recurses", peak-base, depth)
	}
	_, err = Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil, Limits{MaxDeltaDepth: depth - 1})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("a chain one level past MaxDeltaDepth: %v, want ErrLimit", err)
	}
}

// F6: the resolver's stack is charged: a live limit too small for a deep
// chain's frames is refused, not run on an unaccounted stack.
func TestDeepChainStackIsCharged(t *testing.T) {
	pack := deltaChainPack(5000)
	gen := detRun(t, pack, nil, Limits{MaxDeltaDepth: 5000}, false)
	if gen.err != nil {
		t.Fatal(gen.err)
	}
	_, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), nil,
		Limits{MaxDeltaDepth: 5000, MaxLiveBytes: gen.b.peakLive / 2})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("half the live bytes of a deep chain: %v, want ErrLimit", err)
	}
}

// F7: thin bases appended to the quarantine file count against what the call
// may write, not only the received bytes.
func TestThinBasesAreChargedToTheQuarantine(t *testing.T) {
	st := mapStore{}
	rng := rand.New(rand.NewSource(1))
	var objs []pobj
	for k := 0; k < 16; k++ {
		big := make([]byte, 4<<20)
		rng.Read(big)
		id := st.add(Blob, big)
		d := append(append(varint(uint64(len(big))), varint(1004)...), append(copyOp(0, 1000), 4, 't', 'a', byte(k), 'l')...)
		objs = append(objs, pobj{typ: typeRefDelta, ref: id, data: d})
	}
	pack := fastPack(objs)
	dir := t.TempDir()
	// At the DEFAULTS (round 4: this passed only with MaxPackBytes of 1 MiB, and
	// a push of 158 bytes wrote 75.5 MB at the defaults).
	_, err := Index(context.Background(), bytes.NewReader(pack), dir, st, Limits{})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("%d bytes received, 64 MiB of bases appended at the defaults: %v, want ErrLimit", len(pack), err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("%d files left in the quarantine", len(ents))
	}
	if _, err := Index(context.Background(), bytes.NewReader(pack), t.TempDir(), st,
		Limits{MaxTotalBytes: 512 << 20, MaxLiveBytes: 64 << 20, MaxQuarantineBytes: 80 << 20}); err != nil {
		t.Fatalf("with MaxQuarantineBytes raised: %v", err)
	}
	if err := (Limits{MaxQuarantineBytes: -1}).Validate(); err == nil {
		t.Fatal("a negative MaxQuarantineBytes is valid")
	}
	_ = fmt.Sprint
}
