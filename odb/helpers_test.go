package odb

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func zbytes(b []byte) []byte {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func oid(t packfile.Type, data []byte) packfile.ID {
	id, err := hashObject(t, data)
	if err != nil {
		panic(err)
	}
	return id
}

func encHeader(kind int, size uint64) []byte {
	c := byte(kind<<4) | byte(size&15)
	size >>= 4
	out := []byte{}
	for size != 0 {
		out = append(out, c|0x80)
		c = byte(size & 0x7f)
		size >>= 7
	}
	return append(out, c)
}

func encOfs(rel uint64) []byte {
	var b [12]byte
	i := len(b) - 1
	b[i] = byte(rel & 127)
	for rel >>= 7; rel != 0; rel >>= 7 {
		rel--
		i--
		b[i] = 0x80 | byte(rel&127)
	}
	return b[i:]
}

func varint(n uint64) []byte {
	var out []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}

// insertDelta is a delta from a base of baseLen bytes to target, by inserts only.
func insertDelta(baseLen int, target []byte) []byte {
	d := append(varint(uint64(baseLen)), varint(uint64(len(target)))...)
	for len(target) > 0 {
		n := len(target)
		if n > 127 {
			n = 127
		}
		d = append(d, byte(n))
		d = append(d, target[:n]...)
		target = target[n:]
	}
	return d
}

// pb builds a pack by hand.
type pb struct {
	buf  bytes.Buffer
	offs []int64
	ids  []packfile.ID
}

func newPB() *pb {
	p := &pb{}
	p.buf.WriteString("PACK\x00\x00\x00\x02\x00\x00\x00\x00")
	return p
}

func (p *pb) add(id packfile.ID, parts ...[]byte) int64 {
	off := int64(p.buf.Len())
	for _, x := range parts {
		p.buf.Write(x)
	}
	p.offs = append(p.offs, off)
	p.ids = append(p.ids, id)
	return off
}

func (p *pb) base(kind packfile.Type, content []byte) int64 {
	return p.add(oid(kind, content), encHeader(int(kind), uint64(len(content))), zbytes(content))
}

// ofs adds an OFS_DELTA over the entry at baseOff, whose result is want.
func (p *pb) ofs(kind packfile.Type, baseOff int64, baseLen int, want []byte) int64 {
	d := insertDelta(baseLen, want)
	off := int64(p.buf.Len())
	return p.add(oid(kind, want), encHeader(6, uint64(len(d))), encOfs(uint64(off-baseOff)), zbytes(d))
}

func (p *pb) ref(kind packfile.Type, base packfile.ID, baseLen int, want []byte) int64 {
	d := insertDelta(baseLen, want)
	return p.add(oid(kind, want), encHeader(7, uint64(len(d))), base[:], zbytes(d))
}

func (p *pb) bytes() []byte {
	b := append([]byte(nil), p.buf.Bytes()...)
	binary.BigEndian.PutUint32(b[8:], uint32(len(p.offs)))
	sum := sha1.Sum(b)
	return append(b, sum[:]...)
}

// buildIdx writes an idx v2 for the entries.
func buildIdx(ids []packfile.ID, offs []int64, packSum []byte) []byte {
	return buildIdxCRC(ids, offs, nil, packSum)
}

// buildIdxCRC is buildIdx with the CRC32 of each entry (nil: zeros).
func buildIdxCRC(ids []packfile.ID, offs []int64, crcs []uint32, packSum []byte) []byte {
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return bytes.Compare(ids[order[a]][:], ids[order[b]][:]) < 0 })
	var fan [256]uint32
	for _, i := range order {
		fan[ids[i][0]]++
	}
	for i := 1; i < 256; i++ {
		fan[i] += fan[i-1]
	}
	var out bytes.Buffer
	out.Write([]byte{0xff, 't', 'O', 'c', 0, 0, 0, 2})
	for _, f := range fan {
		binary.Write(&out, binary.BigEndian, f)
	}
	for _, i := range order {
		out.Write(ids[i][:])
	}
	for _, i := range order {
		var c uint32
		if crcs != nil {
			c = crcs[i]
		}
		binary.Write(&out, binary.BigEndian, c)
	}
	var large []uint64
	for _, i := range order {
		if offs[i] >= 1<<31 {
			binary.Write(&out, binary.BigEndian, uint32(0x80000000)|uint32(len(large)))
			large = append(large, uint64(offs[i]))
		} else {
			binary.Write(&out, binary.BigEndian, uint32(offs[i]))
		}
	}
	for _, l := range large {
		binary.Write(&out, binary.BigEndian, l)
	}
	out.Write(packSum)
	sum := sha1.Sum(out.Bytes())
	out.Write(sum[:])
	return out.Bytes()
}

// install writes the pack and its idx into an objects dir.
func (p *pb) install(t testing.TB, objects string) {
	t.Helper()
	pk := p.bytes()
	installRaw(t, objects, pk, buildIdxCRC(p.ids, p.offs, p.crcs(pk), pk[len(pk)-20:]))
}

// crcs is the CRC32 of every entry of the pack pk built from p.
func (p *pb) crcs(pk []byte) []uint32 {
	ends := append(append([]int64(nil), p.offs...), int64(len(pk)-20))
	slices.Sort(ends)
	out := make([]uint32, len(p.offs))
	for i, o := range p.offs {
		k, _ := slices.BinarySearch(ends, o)
		out[i] = crc32.ChecksumIEEE(pk[o:ends[k+1]])
	}
	return out
}

var packSeq int

// lastPack is the base path (no extension) of the pack installRaw wrote last.
var lastPack string

func installRaw(t testing.TB, objects string, pk, ix []byte) {
	t.Helper()
	packSeq++
	dir := filepath.Join(objects, "pack")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "pack-"+string(rune('a'+packSeq%26))+itoa(packSeq))
	lastPack = name
	if err := os.WriteFile(name+".pack", pk, 0o644); err != nil {
		t.Fatal(err)
	}
	// Renamed into place, as git does: a store that scans meanwhile never sees
	// an idx that is not whole.
	tmp := filepath.Join(dir, "tmp_idx_"+itoa(packSeq))
	if err := os.WriteFile(tmp, ix, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, name+".idx"); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func writeLoose(t testing.TB, objects string, id packfile.ID, raw []byte) {
	t.Helper()
	h := id.String()
	if err := os.MkdirAll(filepath.Join(objects, h[:2]), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(objects, h[:2], h[2:]), zbytes(raw), 0o444); err != nil {
		t.Fatal(err)
	}
}

func looseRaw(typ string, body []byte) []byte {
	return append([]byte(typ+" "+itoa(len(body))+"\x00"), body...)
}

func newObjects(t testing.TB) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(filepath.Join(d, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func mustOpen(t testing.TB, dir string, l Limits) *Store {
	t.Helper()
	s, err := Open(dir, l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
