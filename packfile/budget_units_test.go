package packfile

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

// The aggregate bounds of the detector hide a table counted in elements when
// other tables dominate, so the unit of each charge is asserted on its own: the
// bytes charged for a table are the bytes of its backing array.

func TestGrowToChargesTheBytesOfTheBackingArray(t *testing.T) {
	b := newBudget(Limits{}.withDefaults())
	s, err := growTo(b, []entry(nil), 100)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(cap(s)) * int64(unsafe.Sizeof(entry{})); b.live != want {
		t.Fatalf("charged %d live bytes for a table of %d entries of %d bytes (%d)", b.live, cap(s), unsafe.Sizeof(entry{}), want)
	}
	s, err = growTo(b, s, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(cap(s)) * int64(unsafe.Sizeof(entry{})); b.live != want {
		t.Fatalf("after growth: charged %d, the table holds %d bytes", b.live, want)
	}
	if b.peakLive <= b.live {
		t.Fatalf("the peak %d does not count the old table beside the new one (%d)", b.peakLive, b.live)
	}
}

func TestIDTableChargesFourBytesPerSlot(t *testing.T) {
	b := newBudget(Limits{}.withDefaults())
	ents := make([]entry, 5000)
	var tab idTable
	for i := range ents {
		binary.LittleEndian.PutUint32(ents[i].id[:], uint32(i)*2654435761)
		binary.BigEndian.PutUint32(ents[i].id[16:], uint32(i))
		if dup, err := tab.put(b, ents, int32(i)); err != nil || dup {
			t.Fatalf("put %d: dup %v err %v", i, dup, err)
		}
	}
	if want := int64(len(tab.slots)) * 4; b.live != want {
		t.Fatalf("charged %d live bytes for %d slots (%d bytes)", b.live, len(tab.slots), want)
	}
}

func TestLinkSinkChargesTheBytesOfTheLinks(t *testing.T) {
	b := newBudget(Limits{}.withDefaults())
	s := &linkSink{b: b, max: 1 << 20}
	for i := 0; i < 3000; i++ {
		if err := s.add(Link{}); err != nil {
			t.Fatal(err)
		}
	}
	if want := int64(cap(s.links)) * int64(unsafe.Sizeof(Link{})); b.live != want {
		t.Fatalf("charged %d live bytes for %d links (%d bytes)", b.live, cap(s.links), want)
	}
}

// The scratch buffer is kept when it is large enough, and replaced, charged
// whole and with the old one released, when it is not.
func TestGrowScratchKeepsWhatFits(t *testing.T) {
	ix := &indexer{b: &budget{maxLive: 150, maxInfl: 1 << 20}}
	ix.scratch = make([]byte, 0, 100)
	ix.b.live = 100
	if err := ix.growScratch(100); err != nil || cap(ix.scratch) != 100 || ix.b.live != 100 {
		t.Fatalf("a buffer that fits: err %v cap %d live %d", err, cap(ix.scratch), ix.b.live)
	}
	ix.b.maxLive = 1 << 20
	if err := ix.growScratch(300); err != nil || cap(ix.scratch) != 300 || ix.b.live != 300 {
		t.Fatalf("a buffer that does not: err %v cap %d live %d", err, cap(ix.scratch), ix.b.live)
	}
}
