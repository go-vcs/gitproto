package packfile

import (
	"hash/maphash"
	"unsafe"
)

// budget is the one account an untrusted pack is charged to. Index creates it
// once and every allocation and every inflated byte of the call goes through
// it, in BYTES (never elements), BEFORE the allocation or the inflate:
//
//   - live: what is held in memory at once (the tables, the links, the scratch
//     buffer, the delta payloads, results and bases). It is charged when the
//     memory is allocated and released when it is dropped; a table that is
//     replaced by a larger one is charged in full before the old one is
//     released, so the peak of the transition is counted;
//   - inflated: the work done, which only grows: every byte inflated (an
//     entry's data or a delta stream, in either pass), every delta result
//     produced and every base read from the store.
//
// There is no way to make a budget outside this file: newBudget is unexported
// and no API takes a nil budget to mean "make one".
type budget struct {
	maxLive  int64
	maxInfl  int64
	live     int64
	inflated int64
	peakLive int64

	// disk is what has been written to the quarantine directory's pack file
	// (the received stream, then each appended base), against maxDisk.
	maxDisk int64
	disk    int64

	// watch is the tests' seam: it is called with the live bytes charged so
	// far and the charge about to be accepted, on the caller's goroutine,
	// before the allocation that charge pays for.
	watch func(live, n int64)

	// inject is the tests' second seam: when it returns true the charge is
	// refused as if the limit had been reached, so that a test can fail every
	// charge point of a call in turn and see each refusal surface as an error.
	inject func() bool
}

// newBudget makes the account of one call (lim has its defaults filled).
func newBudget(lim Limits) *budget {
	return &budget{maxLive: lim.MaxLiveBytes, maxInfl: lim.MaxTotalBytes, maxDisk: lim.MaxQuarantineBytes}
}

// chargeDisk accounts n bytes about to be written to the quarantine pack file.
func (b *budget) chargeDisk(n int64) error {
	if n < 0 {
		panic("packfile: negative charge")
	}
	if n > b.maxDisk-b.disk || b.inject != nil && b.inject() {
		return limitErr("more than %d bytes written to the quarantine", b.maxDisk)
	}
	b.disk += n
	return nil
}

// chargeLive accounts n bytes about to be allocated.
func (b *budget) chargeLive(n int64) error {
	if n < 0 {
		panic("packfile: negative charge")
	}
	if n > b.maxLive-b.live || b.inject != nil && b.inject() { // overflow-free
		return limitErr("more than %d bytes held while resolving deltas", b.maxLive)
	}
	if b.watch != nil {
		b.watch(b.live, n)
	}
	b.live += n
	if b.live > b.peakLive {
		b.peakLive = b.live
	}
	return nil
}

// releaseLive gives back n bytes that were dropped.
func (b *budget) releaseLive(n int64) { b.live -= n }

// chargeInflated accounts n bytes about to be inflated or produced.
func (b *budget) chargeInflated(n int64) error {
	if n < 0 {
		panic("packfile: negative charge")
	}
	if n > b.maxInfl-b.inflated || b.inject != nil && b.inject() {
		return limitErr("objects total more than %d bytes", b.maxInfl)
	}
	b.inflated += n
	return nil
}

// growTo returns s with room for at least want elements, charging the new
// backing array (whole, before it is allocated) while the old one is still
// charged, then releasing the old one: a growing table is never counted at
// less than its real peak. s keeps its length.
func growTo[T any](b *budget, s []T, want int) ([]T, error) {
	if want <= cap(s) {
		return s, nil
	}
	var zero T
	size := int64(unsafe.Sizeof(zero))
	n := max(want, 2*cap(s), 16)
	if err := b.chargeLive(int64(n) * size); err != nil {
		// The doubling may not fit when the exact size does.
		n = want
		if err := b.chargeLive(int64(n) * size); err != nil {
			return s, err
		}
	}
	t := make([]T, len(s), n)
	copy(t, s)
	b.releaseLive(int64(cap(s)) * size)
	return t, nil
}

// idTable maps an object id to the index of its entry: open addressing over
// int32 slots (entry index + 1, 0 is empty), comparing against the entry table,
// so its memory is exactly 4 bytes per slot, charged to the budget.
type idTable struct {
	slots []int32
	n     int
	// probes counts the occupied slots an insertion walked past: the tests'
	// measure that the table does not degrade into a list.
	probes int64
}

// idSeed keys idHash, once per process and unpredictable: an object id is a
// hash already, but the sender of a pack CHOOSES its ids (SHA-1 is cheap to
// grind for a few bits), so taking 4 raw bytes of them let a sender cluster
// every id in one window of the table and make each insertion walk the
// cluster (100 000 such ids took 6.9 s instead of 84 ms). A keyed hash makes
// the cluster unreachable without the key.
var idSeed = maphash.MakeSeed()

func idHash(id *ID) uint32 {
	h := maphash.Bytes(idSeed, id[:])
	return uint32(h ^ h>>32)
}

func (t *idTable) get(ents []entry, id ID) (int32, bool) {
	if len(t.slots) == 0 {
		return 0, false
	}
	mask := uint32(len(t.slots) - 1)
	for h := idHash(&id) & mask; ; h = (h + 1) & mask {
		s := t.slots[h]
		if s == 0 {
			return 0, false
		}
		if ents[s-1].id == id {
			return s - 1, true
		}
	}
}

// put records entry idx, whose id is ents[idx].id; it reports an entry that
// already has this id.
func (t *idTable) put(b *budget, ents []entry, idx int32) (dup bool, err error) {
	if (t.n+1)*2 > len(t.slots) {
		size := max(len(t.slots)*2, 64)
		if err := b.chargeLive(int64(size) * 4); err != nil {
			return false, err
		}
		old := t.slots
		t.slots = make([]int32, size)
		mask := uint32(size - 1)
		for _, s := range old {
			if s == 0 {
				continue
			}
			h := idHash(&ents[s-1].id) & mask
			for t.slots[h] != 0 {
				t.probes++
				h = (h + 1) & mask
			}
			t.slots[h] = s
		}
		b.releaseLive(int64(len(old)) * 4)
	}
	mask := uint32(len(t.slots) - 1)
	h := idHash(&ents[idx].id) & mask
	for ; t.slots[h] != 0; h = (h + 1) & mask {
		t.probes++
		if ents[t.slots[h]-1].id == ents[idx].id {
			return true, nil
		}
	}
	t.slots[h] = idx + 1
	t.n++
	return false, nil
}

// linkSink collects the links of the objects of a pack. Its growth is charged
// to the budget before each reallocation, and a parse that crosses max is
// refused before the link that crosses it is stored.
type linkSink struct {
	b     *budget // nil: not accounted (the public ParseObject)
	links []Link
	max   int

	// alive, when set, is asked every scanSlice bytes of names scanned, so a
	// parse that outlasts the deadline stops; the same bytes are charged to b.
	alive func() error
	work  int64
	// cands is the tree parser's stack of duplicate candidates (git's
	// name_stack); its growth is charged to b.
	cands [][]byte
}

// scanSlice is how many bytes of names are scanned between two looks at the
// deadline (and two charges of that work).
const scanSlice = 64 << 10

// scan accounts n bytes of a name about to be checked: charged to the work
// budget and, once per slice, the deadline is asked.
func (s *linkSink) scan(n int) error {
	s.work += int64(n)
	if s.work < scanSlice {
		return nil
	}
	w := s.work
	s.work = 0
	if s.b != nil {
		if err := s.b.chargeInflated(w); err != nil {
			return err
		}
	}
	if s.alive != nil {
		return s.alive()
	}
	return nil
}

func (s *linkSink) add(l Link) error {
	if len(s.links) >= s.max {
		return errLinks()
	}
	if s.b != nil && len(s.links) == cap(s.links) {
		var err error
		if s.links, err = growTo(s.b, s.links, len(s.links)+1); err != nil {
			return err
		}
	}
	s.links = append(s.links, l)
	return nil
}
