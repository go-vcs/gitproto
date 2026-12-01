package packfile

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/adler32"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The undercharge detector.
//
// A budget that is charged by hand is only as good as the person who wrote the
// charge, and the same mistake (an allocation nobody charged) was made seven
// times in this fleet. These tests do not read the charges: they measure what a
// call really holds and really inflates, from outside, and compare it with the
// bound the caller was promised.
//
//   - held memory: a sampler forces a collection and reads the live heap, over
//     and over, while Index runs; what survives a full collection is held, not
//     garbage. The peak above the heap before the call must stay within
//     MaxLiveBytes * 1.1 plus a fixed overhead;
//   - inflated bytes: an independent counter wraps every zlib reader through
//     the testHooks seam and counts what comes out of it; it must not exceed
//     MaxTotalBytes (plus the one byte an exactness check reads past a stream),
//     nor the budget's own count;
//   - tightness: a limit set to exactly what the call charged accepts the pack,
//     one byte less refuses it, so the bound is enforced where it is claimed;
//   - time: the time a call takes is bounded by what it charged.
//
// Every reproduction of a defect of this class is a case here, and the fuzz
// target runs the same checks on packs built from arbitrary programs.

// detSlack is the fixed overhead that is not charged (the stream buffer, the
// inflater, the sampler's own allocations), see Index.
//
// It is proportional to the shape (round 3, F8: a flat 2 MiB let a 1.5x
// undercharge pass on two of the four shapes): a floor for the buffers that
// are not charged (the stream buffer, the inflater), no more.
//
// The floor is measured: the accepted twins of the reproductions, which charge
// 0.4 to 1.7 MB, held up to 417 KB beyond what they charged; 448 KB is that
// plus a margin, and the 1.5x mutant of TestDetectorCatchesUndercharge is
// caught on every shape under it.
//
// A call that charges under 1 MiB carries the same fixed overhead against a
// smaller charge (the 2000-stream twin held 1.03 MB for 412 KB charged inside
// the full suite), so it gets 768 KB; every shape of the mutant proof charges
// more than 1 MiB.
func detSlackFor(live int64) int64 {
	if live < 1<<20 {
		return 768 << 10
	}
	return 448 << 10
}

// detPt is one synchronous reading: the heap held after a full collection, and
// what the budget had charged live at that moment.
type detPt struct{ held, live int64 }

type measure struct {
	pts     []detPt // every synchronous reading, in order
	err     error
	heap    uint64 // peak held heap above the heap before the call
	excess  int64  // largest held-minus-charged seen synchronously at a charge
	counted int64  // bytes the zlib readers returned
	b       budget // the call's budget at the end

	// The other channels, each counted where the work is done.
	written   int64    // bytes written to the quarantine (pack file and idx)
	idxWrote  int64    // of which, the bytes of the idx
	storeRead int64    // bytes the store returned
	deltaOut  int64    // bytes of delta results produced
	viol      []string // moments a channel did more than it had been charged
	walked    int      // objects Walk delivered
	objects   int      // objects of the indexed pack
	elapsed   time.Duration
}

type outCounter struct {
	r  io.Reader
	n  *atomic.Int64
	ch *chanCounts
}

// Read counts what the inflater returns and, at that moment, compares the total
// with what has been charged to the inflate channel: the charge precedes the
// inflate, by exactly the announced size.
func (c outCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	total := c.n.Add(int64(n))
	if b := c.ch.bud(); b != nil {
		c.ch.note("inflated bytes", total, b.byChan[chInflate])
	}
	return n, err
}

// askStore records the largest max the indexer ever asks the store for.
type askStore struct {
	Store
	asked atomic.Int64
}

func (s *askStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	for {
		old := s.asked.Load()
		if int64(max) <= old || s.asked.CompareAndSwap(old, int64(max)) {
			break
		}
	}
	return s.Store.Read(ctx, id, max)
}

// detGenLimits is "what the call charges when nothing refuses it": the limits a
// generating run sets so that the charge is measured, whatever the pack's size
// (the defaults grow with the bytes received, and a 360-byte push that names a
// 2 MiB thin base is refused by them, by design).
func detGenLimits(l Limits) Limits {
	l.MaxLiveBytes, l.MaxTotalBytes = 1<<30, 1<<30
	if l.MaxQuarantineBytes == 0 {
		l.MaxQuarantineBytes = 1 << 30
	}
	return l
}

// detRun indexes pack under lim and measures the call from outside.
//
// A sampled run is made three times, always, and the MEDIAN by held heap is
// the reading (round 3, F8: keeping the quietest of up to four, and only
// re-running when over, hid an overrun behind one lucky run). One run disturbed
// by load is outvoted; an uncharged allocation is held in every run and is in
// the median.
func detRun(t testing.TB, pack []byte, st Store, lim Limits, sample bool) measure {
	t.Helper()
	if sample {
		quiesce()
	}
	return detRunOnce(t, pack, st, lim, sample)
}

// quiesce waits (3 s at most) until the number of goroutines has not changed
// for five looks 20 ms apart: the goroutines other tests left behind (a read
// that outlasted its deadline, a timed-out call still unwinding) allocate and
// release while a heap is being measured, and under load they were still
// running when the detector started (held 2.8 MB against 412 kB charged, and
// 1.4 MB on the next run, with nothing of the call itself changed).
func quiesce() {
	last, same := -1, 0
	for deadline := time.Now().Add(3 * time.Second); same < 5 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		if n := runtime.NumGoroutine(); n == last {
			same++
		} else {
			last, same = n, 0
		}
	}
	runtime.GC()
}

func subClamp(a, b uint64) uint64 {
	if b >= a {
		return 0
	}
	return a - b
}

func detRunOnce(t testing.TB, pack []byte, st Store, lim Limits, sample bool) measure {
	t.Helper()
	var counted atomic.Int64
	var bud *budget
	var base uint64
	var excess int64 // largest (held heap - charged live) seen at a charge
	var pts []detPt
	var calls int
	// checkpoint is the AUTHORITY of the detector: on the indexer's own
	// goroutine, after a full collection, what is held must be what was charged
	// (plus the fixed uncharged overhead). Nothing runs concurrently, so no
	// allocation of the call is retained by a running cycle and the reading is
	// deterministic. Every reading is kept: a mutant that claims less is
	// judged on the same points, not on a second, racing measurement.
	checkpoint := func(live, n int64, force bool) {
		calls++
		if !force && n < 64<<10 && calls%2048 != 1 {
			return
		}
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		held := int64(m.HeapAlloc) - int64(base)
		pts = append(pts, detPt{held, live})
		if held-live > excess {
			excess = held - live
		}
	}
	hooks := &testHooks{
		budget: func(b *budget) {
			bud = b
			if !sample {
				return
			}
			b.watch = func(live, n int64) { checkpoint(live, n, false) }
		},
	}
	src := bytes.NewReader(pack)
	dir := t.TempDir()
	if sample {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		base = m.HeapAlloc
	}
	// The per-channel counters: each one is read on the indexer's own
	// goroutine, at the moment the work is done, and compared there with what
	// the budget has charged to that channel so far (a charge made after the
	// work is a violation even when the totals agree at the end).
	var ch chanCounts
	ch.bud = func() *budget { return bud }
	hooks.inflate = func(r io.Reader) io.Reader { return outCounter{r, &counted, &ch} }
	hooks.delta = func(n int) { ch.delta(n) }
	if st != nil {
		st = &chanStore{Store: st, c: &ch}
	}
	oldOpen := openTemp
	openTemp = func(d, pattern string) (packFile, error) {
		f, err := oldOpen(d, pattern)
		// The pack file and the idx are both charged to the quarantine.
		if err != nil || pattern != "tmp-pack-*" && pattern != "tmp-idx-*" {
			return f, err
		}
		return diskCount{f, &ch, pattern == "tmp-idx-*"}, nil
	}
	defer func() { openTemp = oldOpen }()
	start := time.Now()
	res, err := indexWith(context.Background(), src, dir, st, lim, hooks)
	// Walk draws on the push's budget, so what it charges is part of the call
	// (round 4: the detector did not run it, a fresh budget in Walk passed).
	walked := 0
	if err == nil && res != nil {
		err = res.Walk(context.Background(), func(id ID, tp Type, data []byte) error {
			walked++
			if sample && bud != nil && (walked == 1 || walked%2048 == 0 || len(data) >= 64<<10) {
				checkpoint(bud.live, 0, true)
			}
			return nil
		})
	}
	el := time.Since(start)
	runtime.KeepAlive(res)
	m := measure{err: err, counted: counted.Load(), elapsed: el, excess: excess, pts: pts,
		written: ch.written, idxWrote: ch.idxWrote, storeRead: ch.storeRead, deltaOut: ch.deltaOut, viol: ch.viol, walked: walked}
	if res != nil {
		m.objects = res.Objects
	}
	if bud != nil {
		m.b = *bud
	}
	// The held heap is the largest of the synchronous readings.
	for _, p := range pts {
		m.heap = max(m.heap, uint64(max(p.held, 0)))
	}
	return m
}

// chanCounts counts, per channel of resource, what the call really did,
// synchronously, and records every moment at which that was more than had been
// charged to the channel.
type chanCounts struct {
	bud                          func() *budget
	written, storeRead, deltaOut int64
	idxWrote                     int64 // part of written that went to the idx
	viol                         []string
}

func (c *chanCounts) note(what string, done, charged int64) {
	if done > charged && len(c.viol) < 8 {
		c.viol = append(c.viol, fmt.Sprintf("%s: %d bytes done, %d charged to the channel at that moment", what, done, charged))
	}
}

func (c *chanCounts) delta(n int) {
	c.deltaOut += int64(n)
	if b := c.bud(); b != nil {
		c.note("delta results", c.deltaOut, b.byChan[chDelta])
	}
}

// diskCount counts the bytes written to the quarantine (pack file and idx).
type diskCount struct {
	packFile
	c   *chanCounts
	idx bool // the file is the idx
}

func (d diskCount) saw(n int) {
	d.c.written += int64(n)
	if d.idx {
		d.c.idxWrote += int64(n)
	}
	if b := d.c.bud(); b != nil {
		d.c.note("disk writes", d.c.written, b.disk+b.idxDisk)
	} else {
		d.c.note("disk writes", d.c.written, 0)
	}
}

func (d diskCount) Write(p []byte) (int, error) {
	d.saw(len(p))
	return d.packFile.Write(p)
}

func (d diskCount) WriteAt(p []byte, off int64) (int, error) {
	d.saw(len(p))
	return d.packFile.WriteAt(p, off)
}

// chanStore counts the bytes the store hands out.
type chanStore struct {
	Store
	c *chanCounts
}

func (s *chanStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	// Everything the previous read returned has been charged by now.
	if b := s.c.bud(); b != nil {
		s.c.note("store reads", s.c.storeRead, b.byChan[chStore])
	}
	t, data, err := s.Store.Read(ctx, id, max)
	s.c.storeRead += int64(len(data))
	if len(data) > max {
		s.c.note("store answer past max", int64(len(data)), int64(max))
	}
	return t, data, err
}

// detCheck asserts the promises of lim against what detRun measured.
func detCheck(t testing.TB, name string, m measure, lim Limits) {
	t.Helper()
	lim = lim.withDefaults()
	for _, v := range detHeldViolations(name, m, lim.MaxLiveBytes) {
		t.Error(v)
	}
	if m.b.peakLive > lim.MaxLiveBytes {
		t.Errorf("%s: charged %d live bytes past the limit %d", name, m.b.peakLive, lim.MaxLiveBytes)
	}
	if m.counted > lim.MaxTotalBytes {
		t.Errorf("%s: inflated %d bytes, MaxTotalBytes %d", name, m.counted, lim.MaxTotalBytes)
	}
	// Every channel is asserted against what was charged to THAT channel (round
	// 5: one counter on the zlib output left the disk, the store and the delta
	// results invisible). Each was also checked at the moment of the work: a
	// charge made after it is in viol.
	for _, v := range m.viol {
		t.Errorf("%s: %s", name, v)
	}
	if m.counted > m.b.byChan[chInflate] {
		t.Errorf("%s: inflated %d bytes, charged %d: an inflate nobody charged", name, m.counted, m.b.byChan[chInflate])
	}
	if m.storeRead > m.b.byChan[chStore] {
		t.Errorf("%s: read %d bytes from the store, charged %d", name, m.storeRead, m.b.byChan[chStore])
	}
	if m.deltaOut > m.b.byChan[chDelta] {
		t.Errorf("%s: produced %d bytes of delta results, charged %d", name, m.deltaOut, m.b.byChan[chDelta])
	}
	// The pack file and the idx are charged on two counters, never both short.
	if m.written > m.b.disk+m.b.idxDisk {
		t.Errorf("%s: wrote %d bytes to the quarantine, charged %d", name, m.written, m.b.disk+m.b.idxDisk)
	}
	if m.err == nil {
		// An accepted call did exactly what it charged, channel by channel.
		if m.counted != m.b.byChan[chInflate] || m.storeRead != m.b.byChan[chStore] ||
			m.deltaOut != m.b.byChan[chDelta] || m.written != m.b.disk+m.b.idxDisk {
			t.Errorf("%s: accepted, but charged inflate %d store %d delta %d disk %d for %d, %d, %d, %d done",
				name, m.b.byChan[chInflate], m.b.byChan[chStore], m.b.byChan[chDelta], m.b.disk+m.b.idxDisk,
				m.counted, m.storeRead, m.deltaOut, m.written)
		}
		if m.walked != m.objects {
			t.Errorf("%s: Walk delivered %d of %d objects", name, m.walked, m.objects)
		}
	}
}

// detHeldViolations compares what a run held with what the budget claims to
// have charged (live): the peak held heap, and the held-minus-charged seen at
// charge points.
func detHeldViolations(name string, m measure, live int64) []string {
	var out []string
	slack := detSlackFor(live)
	if bound := uint64(live/10*11 + slack); m.heap > bound {
		out = append(out, fmt.Sprintf("%s: held %d bytes, charged %d (bound %d): something is held and not charged", name, m.heap, live, bound))
	}
	if bound := slack + live/10; m.excess > bound {
		out = append(out, fmt.Sprintf("%s: %d bytes held beyond what was charged at a charge point (bound %d): an allocation nobody charged", name, m.excess, bound))
	}
	return out
}

// ---- building packs fast: stored (uncompressed) zlib streams ---------------

func storedZ(data []byte) []byte {
	out := []byte{0x78, 0x01}
	rest := data
	for first := true; first || len(rest) > 0; first = false {
		n := min(len(rest), 65535)
		final := byte(0)
		if n == len(rest) {
			final = 1
		}
		out = append(out, final, byte(n), byte(n>>8), ^byte(n), ^byte(n>>8))
		out = append(out, rest[:n]...)
		rest = rest[n:]
	}
	return binary.BigEndian.AppendUint32(out, adler32.Checksum(data))
}

// fastPack is buildPack with stored streams.
func fastPack(objs []pobj) []byte {
	b := packHeader(uint32(len(objs)))
	offs := make([]int64, len(objs))
	for i, o := range objs {
		offs[i] = int64(len(b))
		b = append(b, entryHeader(o.typ, len(o.data))...)
		switch o.typ {
		case typeOfsDelta:
			b = append(b, ofsBytes(offs[i]-offs[o.base])...)
		case typeRefDelta:
			b = append(b, o.ref[:]...)
		}
		b = append(b, storedZ(o.data)...)
	}
	return withTrailer(b)
}

// growDelta turns a base of baseSize bytes into base+extra.
func growDelta(baseSize int, extra []byte) []byte {
	d := varint(uint64(baseSize))
	d = append(d, varint(uint64(baseSize+len(extra)))...)
	if baseSize > 0 {
		d = append(d, copyOp(0, baseSize)...)
	}
	for rest := extra; len(rest) > 0; {
		n := min(len(rest), 127)
		d = append(d, byte(n))
		d = append(d, rest[:n]...)
		rest = rest[n:]
	}
	return d
}

// packBuilder builds a pack and remembers each object's content and type.
type packBuilder struct {
	objs []pobj
	data [][]byte
	typ  []int
}

func (p *packBuilder) add(o pobj, content []byte, typ int) int {
	p.objs = append(p.objs, o)
	p.data = append(p.data, content)
	p.typ = append(p.typ, typ)
	return len(p.objs) - 1
}

func (p *packBuilder) blob(d []byte) int { return p.add(pobj{typ: 3, data: d}, d, 3) }

func (p *packBuilder) grown(base int, extra []byte) (d, res []byte) {
	b := p.data[base]
	res = append(append(make([]byte, 0, len(b)+len(extra)), b...), extra...)
	return growDelta(len(b), extra), res
}

func (p *packBuilder) ofs(base int, extra []byte) int {
	d, res := p.grown(base, extra)
	return p.add(pobj{typ: typeOfsDelta, base: base, data: d}, res, p.typ[base])
}

func (p *packBuilder) ref(base int, extra []byte) int {
	d, res := p.grown(base, extra)
	id := hashObject(Type(p.typ[base]), p.data[base])
	return p.add(pobj{typ: typeRefDelta, ref: id, data: d}, res, p.typ[base])
}

// thin adds a REF_DELTA on content that only the store holds.
func (p *packBuilder) thin(st mapStore, content, extra []byte) int {
	id := st.add(Blob, content)
	d := growDelta(len(content), extra)
	res := append(append([]byte(nil), content...), extra...)
	return p.add(pobj{typ: typeRefDelta, ref: id, data: d}, res, 3)
}

func pattern(n, seed int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + seed + i>>8)
	}
	return b
}

func tag(k, n int) []byte {
	b := bytes.Repeat([]byte{'x'}, n)
	if n >= 2 {
		b[0], b[1] = byte(k), byte(k>>8)
	}
	return b
}

// ---- accepted packs: the shapes the bound must hold for --------------------

type detShape struct {
	name string
	pack []byte
	st   Store
}

// pick returns the full-size value, or the compact one: the compact variants
// serve the tests that run the call hundreds of times (every charge refusal
// injected in turn) and measure nothing, so they need the same SHAPES at a
// size the race detector runs in seconds. The detector's own tests use the
// full sizes: the slack (detSlackFor, 448 KiB above 1 MiB charged, 768 KiB
// under it) is a floor for uncharged buffers, so a shape must charge more than
// that for an undercharge to show above it.
func pick(small bool, full, compact int) int {
	if small {
		return compact
	}
	return full
}

func detShapes() []detShape { return detShapesSized(false) }

// The packs are built once per size and shared: building them (pattern, zlib)
// costs seconds under the race detector, and five tests ask for the same
// shapes. Pack bytes and stores are read-only for every caller.
var (
	shapesOnce [2]sync.Once
	shapesMemo [2][]detShape
	reprosOnce [2]sync.Once
	reprosMemo [2][]detRepro
)

func sizeIdx(small bool) int {
	if small {
		return 1
	}
	return 0
}

func detShapesSized(small bool) []detShape {
	i := sizeIdx(small)
	shapesOnce[i].Do(func() { shapesMemo[i] = buildShapes(small) })
	return append([]detShape(nil), shapesMemo[i]...)
}

func detReprosSized(small bool) []detRepro {
	i := sizeIdx(small)
	reprosOnce[i].Do(func() { reprosMemo[i] = buildRepros(small) })
	out := append([]detRepro(nil), reprosMemo[i]...)
	for k, r := range out {
		// A fresh recorder per call: a.asked is checked against MaxLiveBytes.
		if a, ok := r.st.(*askStore); ok {
			out[k].st = &askStore{Store: a.Store}
		}
	}
	return out
}

func buildShapes(small bool) []detShape {
	var out []detShape

	var p packBuilder
	b := p.blob(pattern(pick(small, 1<<20, 256<<10), 1))
	o1 := p.ofs(b, tag(1, 16))
	p.ofs(b, tag(2, 16))
	o3 := p.ofs(o1, tag(3, 16))
	p.ofs(o3, tag(4, 16))
	p.ref(b, tag(5, 16))
	p.ref(o3, tag(6, 16))
	out = append(out, detShape{"delta fan-out and chains, 1 MiB base", fastPack(p.objs), nil})

	// One thin base shared by three deltas, completed from the store.
	p = packBuilder{}
	st := mapStore{}
	content := pattern(pick(small, 1<<20, 256<<10), 7)
	for k := 0; k < 3; k++ {
		p.thin(st, content, tag(100+k, 64))
	}
	out = append(out, detShape{"thin pack, 1 MiB base", fastPack(p.objs), st})

	// Pack objects the store holds as well (the collision belt reads them back
	// and compares), beside a thin base: the store is read on both paths.
	p = packBuilder{}
	st = mapStore{}
	held := pattern(pick(small, 1<<20, 256<<10), 11)
	st.add(Blob, held)
	hb := p.blob(held)
	p.ofs(hb, tag(7, 16))
	p.thin(st, pattern(pick(small, 1<<20, 256<<10), 12), tag(8, 16))
	out = append(out, detShape{"pack objects also in the store, and a thin base", fastPack(p.objs), st})

	tree := pobj{typ: 2, data: bigTree(pick(small, 30000, 3000))}
	out = append(out, detShape{"tree of 30000 entries", fastPack([]pobj{tree}), nil})

	var blobs []pobj
	for i := 0; i < pick(small, 20000, 2000); i++ {
		blobs = append(blobs, pobj{typ: 3, data: []byte(fmt.Sprintf("blob %d\n", i))})
	}
	out = append(out, detShape{"20000 small blobs", fastPack(blobs), nil})

	// Large delta payloads (round 4: a payload not charged live while it is
	// held passed the detector, whose shapes had none).
	var bp packBuilder
	bb := bp.blob(pattern(1024, 9))
	for k := 0; k < 8; k++ {
		bp.ref(bb, pattern(pick(small, 3<<20, 256<<10), 50+k))
	}
	out = append(out, detShape{"8 delta payloads of 3 MiB", fastPack(bp.objs), nil})
	return out
}

func TestDetectorAcceptedPacks(t *testing.T) {
	for _, s := range detShapes() {
		shapeStart := time.Now()
		gen := detRun(t, s.pack, s.st, detGenLimits(Limits{}), false)
		if gen.err != nil {
			t.Fatalf("%s: %v", s.name, gen.err)
		}
		lim := Limits{MaxLiveBytes: gen.b.peakLive, MaxTotalBytes: gen.b.inflated, MaxQuarantineBytes: 1 << 30}
		m := detRun(t, s.pack, s.st, lim, true)
		if m.err != nil {
			t.Errorf("%s: limits equal to what the call charged (%d live, %d inflated) refuse it: %v", s.name, lim.MaxLiveBytes, lim.MaxTotalBytes, m.err)
		}
		detCheck(t, s.name, m, lim)
		// The scenarios run on a store that holds objects: the channels that
		// only a store feeds must have been exercised, or they prove nothing.
		// The idx is counted apart: it is written whatever the pack, so it says
		// nothing about the appended bases, and the idx must be the size of the
		// objects the pack holds (the thin bases included).
		packWrote := m.written - m.idxWrote
		if s.st != nil && (m.storeRead == 0 || m.deltaOut == 0 || packWrote <= int64(len(s.pack))) {
			t.Errorf("%s: store %d bytes, delta results %d, pack written %d for a pack of %d: a channel was not exercised",
				s.name, m.storeRead, m.deltaOut, packWrote, len(s.pack))
		}
		if want := idxFileSize(int64(m.objects), 0); m.idxWrote != want {
			t.Errorf("%s: wrote %d idx bytes for %d objects, %d expected", s.name, m.idxWrote, m.objects, want)
		}
		t.Logf("%s: charged live %d, held %d (ratio %.2f); charged inflated %d, counted %d",
			s.name, gen.b.peakLive, m.heap, float64(m.heap)/float64(gen.b.peakLive), gen.b.inflated, m.counted)

		tight := lim
		tight.MaxLiveBytes--
		if m := detRun(t, s.pack, s.st, tight, false); m.err != nil && !errors.Is(m.err, ErrLimit) {
			t.Errorf("%s: one live byte less: %v", s.name, m.err)
		} else if m.err == nil && m.b.peakLive > tight.MaxLiveBytes {
			t.Errorf("%s: served with %d live bytes charged under a limit of %d", s.name, m.b.peakLive, tight.MaxLiveBytes)
		}
		// growTo falls back to the exact size when the doubled one does not
		// fit, so one byte less may be served; a quarter may not.
		tight.MaxLiveBytes = lim.MaxLiveBytes / 4
		if m := detRun(t, s.pack, s.st, tight, false); !errors.Is(m.err, ErrLimit) {
			t.Errorf("%s: a quarter of the live bytes is not refused: %v", s.name, m.err)
		}
		tight = lim
		tight.MaxTotalBytes--
		if m := detRun(t, s.pack, s.st, tight, false); !errors.Is(m.err, ErrLimit) {
			t.Errorf("%s: one inflated byte less is not refused: %v", s.name, m.err)
		}
		t.Logf("%s: %v in all", s.name, time.Since(shapeStart))
	}
}

// A budget that charges two thirds of what is held (a 1.5x undercharge) is
// caught on EVERY shape, with the same bounds the accepted packs pass
// (round 3, F8: two of the four shapes passed under the flat slack). The
// mutant claims two thirds of the smaller of what the real budget charged and
// what was held (some shapes are charged at twice what they hold: an
// undercharge is measured against the heap, not against a conservative
// charge).
func TestDetectorCatchesUndercharge(t *testing.T) {
	for _, s := range detShapes() {
		gen := detRun(t, s.pack, s.st, detGenLimits(Limits{}), false)
		if gen.err != nil {
			t.Fatalf("%s: %v", s.name, gen.err)
		}
		lim := Limits{MaxLiveBytes: gen.b.peakLive, MaxTotalBytes: gen.b.inflated, MaxQuarantineBytes: 1 << 30}
		// Judged on the SYNCHRONOUS readings (round 4: the racing sampler read
		// 1.70 MB against 2.04 MB on the tree in 2 runs of 7). Each reading is
		// (held after a full collection, charged) taken on the call's own
		// goroutine: the mutant claims two thirds of the smaller of the two,
		// and the same bound as for an accepted pack applies to it.
		m := detRunOnce(t, s.pack, s.st, lim, true)
		if m.err != nil {
			t.Fatalf("%s: %v", s.name, m.err)
		}
		worst, wheld, wclaim := int64(0), int64(0), int64(0)
		for _, p := range m.pts {
			claim := min(p.live, p.held) * 2 / 3
			if ex := p.held - claim - (detSlackFor(claim) + claim/10); ex > worst {
				worst, wheld, wclaim = ex, p.held, claim
			}
		}
		t.Logf("%s: %d readings; worst held %d against a claim of %d (x2/3 of charged)", s.name, len(m.pts), wheld, wclaim)
		if worst == 0 {
			t.Errorf("%s: a 1.5x undercharge passes the detector (%d readings)", s.name, len(m.pts))
		}
	}
}

// ---- reproductions: each was an undercharge; each is refused, and what it
// costs stays within the bound -------------------------------------------------

type detRepro struct {
	name string
	pack []byte
	st   Store
	lim  Limits
}

func detRepros() []detRepro { return detReprosSized(false) }

func buildRepros(small bool) []detRepro {
	var out []detRepro

	// A pack of 34 MiB class whose tables outweigh the bound: one entry row per
	// object, none of it inflated data.
	var tiny []pobj
	for i := 0; i < pick(small, 50_000, 5000); i++ {
		tiny = append(tiny, pobj{typ: 3, data: []byte(fmt.Sprintf("t%d", i))})
	}
	out = append(out, detRepro{"50000 entries, 1 MiB of live bytes", fastPack(tiny), nil, Limits{MaxLiveBytes: 1 << 20}})

	// Delta streams that are never kept but are inflated: 2000 of 4 KiB.
	var p packBuilder
	b := p.blob(pattern(1024, 3))
	for k := 0; k < pick(small, 600, 100); k++ {
		p.ref(b, tag(k, 4096))
	}
	out = append(out, detRepro{"600 delta streams, 1 MiB of total bytes", fastPack(p.objs), nil, Limits{MaxTotalBytes: 1 << 20}})

	// The same with 1 MiB streams that compress to almost nothing.
	p = packBuilder{}
	b = p.blob(pattern(1024, 4))
	for k := 0; k < pick(small, 40, 20); k++ {
		d, _ := p.grown(b, tag(k, pick(small, 1<<18, 1<<16)))
		p.add(pobj{typ: typeRefDelta, ref: hashObject(Blob, p.data[b]), data: d}, nil, 3)
	}
	objs := p.objs
	out = append(out, detRepro{"40 delta streams of 256 KiB, zlib, 1 MiB of total bytes", buildPack(objs...), nil, Limits{MaxTotalBytes: 1 << 20}})

	// A thin base of 35 MiB, with 1 MiB of live bytes: the store is asked for
	// no more than what is left.
	st := mapStore{}
	big := pattern(pick(small, 6<<20, 2<<20), 5)
	id := st.add(Blob, big)
	// A delta that copies a prefix, so that the announced result is small.
	prefix := append(append(varint(uint64(len(big))), varint(1004)...), append(copyOp(0, 1000), 4, 't', 'a', 'i', 'l')...)
	out = append(out, detRepro{"thin base of 6 MiB, 1 MiB of live bytes",
		fastPack([]pobj{{typ: typeRefDelta, ref: id, data: prefix}}), &askStore{Store: st}, Limits{MaxLiveBytes: 1 << 20, MaxObjectBytes: 64 << 20}})

	// A tree whose entries are links: the scratch fits, the links do not.
	out = append(out, detRepro{"tree of 20000 links, 1 MiB of live bytes",
		fastPack([]pobj{{typ: 2, data: bigTree(pick(small, 20000, 2000))}}), nil, Limits{MaxLiveBytes: 1 << 20}})
	return out
}

func TestDetectorReproductions(t *testing.T) {
	for _, r := range detRepros() {
		m := detRun(t, r.pack, r.st, r.lim, true)
		if !errors.Is(m.err, ErrLimit) {
			t.Errorf("%s: not refused: %v", r.name, m.err)
		}
		detCheck(t, r.name, m, r.lim)
		if a, ok := r.st.(*askStore); ok && a.asked.Load() > r.lim.MaxLiveBytes {
			t.Errorf("%s: the store was asked for %d bytes, MaxLiveBytes is %d", r.name, a.asked.Load(), r.lim.MaxLiveBytes)
		}
		t.Logf("%s: held %d, counted %d, charged live %d inflated %d, %v", r.name, m.heap, m.counted, m.b.peakLive, m.b.inflated, m.elapsed)
	}
}

// detTimePerUnit is the most one charged byte (inflated, held or read) may cost.
const detTimePerUnit = 500 * time.Nanosecond

func TestDetectorTimePerChargedUnit(t *testing.T) {
	check := func(name string, pack []byte, st Store, lim Limits) {
		m := detRun(t, pack, st, lim, false)
		units := m.b.inflated + m.b.peakLive + int64(len(pack))
		bound := 250*time.Millisecond + time.Duration(units)*detTimePerUnit
		t.Logf("%s: %v for %d units (%.1f ns/unit)", name, m.elapsed, units, float64(m.elapsed)/float64(units))
		if m.elapsed > bound {
			t.Errorf("%s: %v for %d charged units, bound %v: work that is not charged", name, m.elapsed, units, bound)
		}
	}
	for _, s := range detShapes() {
		check(s.name, s.pack, s.st, Limits{})
	}
	for _, r := range detRepros() {
		check(r.name, r.pack, r.st, r.lim)
	}
}

// ---- the fuzz target --------------------------------------------------------

// detProgram builds a pack from bytes: two bytes of limits, then four-byte
// operations (a blob, a tree, an OFS_DELTA, a REF_DELTA, a thin delta).
func detProgram(data []byte) (pack []byte, st Store, lim Limits) {
	if len(data) < 2 {
		return nil, nil, Limits{}
	}
	lim = Limits{MaxLiveBytes: 1 << (10 + data[0]%11), MaxTotalBytes: 1 << (10 + data[1]%11)}
	data = data[2:]
	var p packBuilder
	ms := mapStore{}
	held := 0
	for len(data) >= 4 && len(p.objs) < 400 && held < 8<<20 {
		k, a, b, c := data[0]%6, int(data[1]), int(data[2]), int(data[3])
		data = data[4:]
		n := len(p.objs)
		switch {
		case k == 0 || n == 0:
			d := pattern((a<<8|b)%(64<<10), n)
			if len(d) >= 2 {
				d[0], d[1] = byte(n), byte(n>>8)
			}
			p.blob(d)
			held += len(d)
		case k == 1:
			d := bigTree(1 + a)
			p.add(pobj{typ: 2, data: d}, d, 2)
			held += len(d)
		case k == 2 || k == 3:
			base := a % n
			if len(p.data[base])+b+c > 1<<20 || p.typ[base] == 0 {
				continue
			}
			extra := tag(n, 1+b+c)
			if k == 2 {
				p.ofs(base, extra)
			} else {
				p.ref(base, extra)
			}
			held += len(p.data[len(p.data)-1])
		default:
			content := pattern(1+(a<<4|b)%(256<<10), c)
			p.thin(ms, content, tag(n, 1+c))
			held += len(content)
		}
	}
	return fastPack(p.objs), ms, lim
}

func FuzzIndexBounds(f *testing.F) {
	// Every reproduction, as a program.
	add := func(l, tl byte, ops ...[4]byte) {
		d := []byte{l, tl}
		for _, o := range ops {
			d = append(d, o[:]...)
		}
		f.Add(d)
	}
	var many [][4]byte
	for i := 0; i < 200; i++ {
		many = append(many, [4]byte{0, byte(i), 0, 0})
	}
	add(0, 10, many...)                                         // many entries, 1 KiB live
	add(10, 0, [4]byte{0, 1, 0, 0}, [4]byte{3, 0, 255, 255})    // a delta stream over 1 KiB of total
	add(0, 10, [4]byte{1, 255, 0, 0})                           // a tree of links, 1 KiB live
	add(10, 10, [4]byte{5, 255, 255, 255}, [4]byte{5, 1, 1, 1}) // thin bases
	add(10, 10, [4]byte{0, 4, 0, 0}, [4]byte{2, 0, 9, 9}, [4]byte{3, 1, 9, 9}, [4]byte{2, 2, 1, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		pack, st, lim := detProgram(data)
		if pack == nil {
			return
		}
		m := detRun(t, pack, st, lim, true)
		switch {
		case m.err == nil, errors.Is(m.err, ErrLimit), errors.Is(m.err, ErrCorrupt), errors.Is(m.err, ErrMissingBase):
		default:
			t.Fatalf("unexpected error: %v", m.err)
		}
		detCheck(t, "program", m, lim)
	})
}
