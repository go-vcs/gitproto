package packfile

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"sort"
)

// finish completes a thin pack (appended bases change the object count, so
// the trailer is recomputed over the whole file), writes the idx and moves
// both files to their final names. The pack is moved first: an idx never
// names a pack that is not there.
func (ix *indexer) finish(dir string, read int64, sum ID) (*Result, error) {
	if ix.appended > 0 {
		// The count, the trailer and the pass that rehashes the whole file are
		// charged before they are done.
		if err := ix.b.chargeDisk(4 + sha1.Size); err != nil {
			return nil, err
		}
		if err := ix.b.chargeWork(chHash, ix.appendAt); err != nil {
			return nil, err
		}
		if err := ix.f.Truncate(ix.appendAt); err != nil {
			return nil, err
		}
		var cnt [4]byte
		binary.BigEndian.PutUint32(cnt[:], uint32(len(ix.ents)))
		if _, err := ix.f.WriteAt(cnt[:], 8); err != nil {
			return nil, err
		}
		h := sha1.New()
		if _, err := io.Copy(h, bufio.NewReaderSize(io.NewSectionReader(ix.f, 0, ix.appendAt), 64<<10)); err != nil {
			return nil, err
		}
		h.Sum(sum[:0])
		if _, err := ix.f.WriteAt(sum[:], ix.appendAt); err != nil {
			return nil, err
		}
	}
	// What was reserved for these tables as the entries were read is released
	// and the real sizes are charged, before they are allocated.
	n := int64(len(ix.ents))
	ix.b.releaseLive(ix.reserved)
	ix.reserved = 0
	nbig := countBig(ix.ents)
	if err := ix.b.chargeLive(n*4 + idxSize(n, nbig) + n*typesEntryBytes); err != nil {
		return nil, err
	}
	order := make([]int32, len(ix.ents))
	for i := range order {
		order[i] = int32(i)
	}
	sort.Slice(order, func(a, b int) bool { return bytes.Compare(ix.ents[order[a]].id[:], ix.ents[order[b]].id[:]) < 0 })

	idx := buildIdx(ix.ents, order, sum)
	// The idx is written to the quarantine too: it is charged like the pack.
	if err := ix.b.chargeIdx(int64(len(idx))); err != nil {
		return nil, err
	}
	if err := ix.f.Sync(); err != nil {
		return nil, err
	}
	if err := ix.f.Close(); err != nil {
		return nil, err
	}
	base := filepath.Join(dir, "pack-"+sum.String())
	tmp := ix.f.Name()
	if err := rename(tmp, base+".pack"); err != nil {
		return nil, err
	}
	if err := writeFileSync(dir, base+".idx", idx); err != nil {
		os.Remove(base + ".pack")
		return nil, err
	}
	types := make(map[ID]Type, len(ix.ents))
	for i := range ix.ents {
		types[ix.ents[i].id] = ix.ents[i].typ
	}
	// The sort order and the idx are garbage now; what the Result keeps (the
	// types map) stays charged, for the walks and checks that draw on this
	// budget after Index.
	ix.b.releaseLive(n*4 + idxSize(n, nbig))
	return &Result{PackPath: base + ".pack", IdxPath: base + ".idx", Checksum: sum,
		Objects: len(ix.ents), Appended: ix.appended, Bases: ix.bases, Types: types, Links: ix.links, Bytes: read, ix: ix}, nil
}

func writeFileSync(dir, final string, data []byte) error {
	f, err := openTemp(dir, "tmp-idx-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = rename(f.Name(), final)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// typesEntryBytes is what a map[ID]Type costs per entry (measured 40 to 57).
const typesEntryBytes = 64

// idxSize is the exact size of a version 2 index of n objects, nbig of which
// have an offset of 2 GiB or more: magic and version, fanout, names, CRCs,
// offsets, the 8-byte offsets, the two checksums. The slice of the 8-byte
// offsets (8 bytes each) is included.
func idxSize(n, nbig int64) int64 {
	return idxFileSize(n, nbig) + nbig*8
}

// idxFileSize is the exact size of the idx file of n objects, nbig of which
// have an offset of 2 GiB or more (gitformat-pack): magic and version (8), the
// fanout (1024), 20 bytes of name + 4 of CRC + 4 of offset per object (28), 8
// bytes per large offset, and the two 20-byte checksums (40).
func idxFileSize(n, nbig int64) int64 {
	return 8 + 1024 + n*(20+4+4) + nbig*8 + 40
}

// autoQuarantineCap is what an automatic MaxQuarantineBytes allows in all: twice
// MaxPackBytes for the pack as received and the thin bases appended to it (its
// own counter, as at v0.5.0), plus autoIdxRoom for the idx written beside it
// (another counter, so the idx's room cannot be spent on bases).
func autoQuarantineCap(l Limits) int64 {
	return satAdd(mulSat(l.MaxPackBytes, 2), autoIdxRoom(l))
}

// autoIdxRoom is the room the idx has in an automatic quarantine. The idx is
// larger than the pack's bytes per object (28 bytes per object, a pack object at
// least 9), so it has a room of its own, but no more than the pack could need:
// the size of the idx of the most objects the pack may hold, the smaller of
// twice MaxObjects (a thin pack appends at most one base per received delta, see
// Validate) and twice MaxPackBytes / 9 (a pack object is at least 9 bytes, bases
// included), every offset past 2 GiB counted as a large one only as far as twice
// MaxPackBytes can reach. A pack that fits MaxPackBytes is therefore never
// refused for the size of its idx.
func autoIdxRoom(l Limits) int64 {
	pack := mulSat(l.MaxPackBytes, 2)
	n := min(2*int64(l.MaxObjects), pack/9)
	big := int64(0)
	if pack > 1<<31 {
		big = min(n, (pack-1<<31)/9)
	}
	return idxFileSize(n, big)
}

// countBig is how many entries have an offset that does not fit the 31 bits of
// the idx's 4-byte offset table (the idx then holds it in the 8-byte table).
func countBig(ents []entry) int64 {
	var nbig int64
	for i := range ents {
		if ents[i].off >= 1<<31 {
			nbig++
		}
	}
	return nbig
}

// buildIdx lays out a version 2 index (gitformat-pack: magic, version, fanout,
// sorted names, CRC32s, 4-byte offsets with the MSB marking an index into the
// 8-byte table, the 8-byte table, pack checksum, index checksum).
func buildIdx(ents []entry, order []int32, pack ID) []byte {
	n := len(ents)
	nbig := countBig(ents)
	big := make([]uint64, 0, nbig)
	b := make([]byte, 0, idxFileSize(int64(n), nbig))
	b = append(b, 0xff, 't', 'O', 'c', 0, 0, 0, 2)
	var fan [256]uint32
	for _, i := range order {
		fan[ents[i].id[0]]++
	}
	var acc uint32
	for _, c := range fan {
		acc += c
		b = binary.BigEndian.AppendUint32(b, acc)
	}
	for _, i := range order {
		b = append(b, ents[i].id[:]...)
	}
	for _, i := range order {
		b = binary.BigEndian.AppendUint32(b, ents[i].crc)
	}
	for _, i := range order {
		off := uint64(ents[i].off)
		if off >= 1<<31 {
			b = binary.BigEndian.AppendUint32(b, 1<<31|uint32(len(big)))
			big = append(big, off)
			continue
		}
		b = binary.BigEndian.AppendUint32(b, uint32(off))
	}
	for _, o := range big {
		b = binary.BigEndian.AppendUint64(b, o)
	}
	b = append(b, pack[:]...)
	h := sha1.Sum(b)
	return append(b, h[:]...)
}
