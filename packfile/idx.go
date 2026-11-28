package packfile

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
)

func entry0(off int64, id ID, typ Type, raw []byte) entry {
	return entry{off: off, id: id, typ: typ, crc: crc32.ChecksumIEEE(raw)}
}

// finish completes a thin pack (appended bases change the object count, so
// the trailer is recomputed over the whole file), writes the idx and moves
// both files to their final names. The pack is moved first: an idx never
// names a pack that is not there.
func (ix *indexer) finish(dir string, read int64, sum ID) (*Result, error) {
	if ix.appended > 0 {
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
	order := make([]int, len(ix.ents))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return bytes.Compare(ix.ents[order[a]].id[:], ix.ents[order[b]].id[:]) < 0 })

	idx := buildIdx(ix.ents, order, sum)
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

// buildIdx lays out a version 2 index (gitformat-pack: magic, version, fanout,
// sorted names, CRC32s, 4-byte offsets with the MSB marking an index into the
// 8-byte table, the 8-byte table, pack checksum, index checksum).
func buildIdx(ents []entry, order []int, pack ID) []byte {
	n := len(ents)
	var big []uint64
	b := make([]byte, 0, 8+1024+n*28+len(pack)*2)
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
