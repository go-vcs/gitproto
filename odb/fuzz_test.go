package odb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

var fuzzLimits = Limits{MaxObjectBytes: 1 << 20, MaxInflateBytes: 4 << 20, MaxDeltaDepth: 50}

func FuzzParseIdx(f *testing.F) {
	ix, size, _, _ := threeIdx(f)
	f.Add(ix, size)
	f.Add(ix[:len(ix)-1], size)
	f.Add([]byte{0xff, 't', 'O', 'c', 0, 0, 0, 2}, int64(100))
	f.Fuzz(func(t *testing.T, data []byte, packSize int64) {
		x, err := parseIdx(data, packSize)
		if err != nil {
			return
		}
		// an accepted idx answers lookups consistently, inside the pack
		for i := 0; i < x.n; i++ {
			if j, ok := x.lookup(x.id(i)); !ok || j != i {
				t.Fatalf("lookup of entry %d = %d, %v", i, j, ok)
			}
			if o := x.offset(i); o < packHeader || o >= packSize-packTrailer {
				t.Fatalf("offset %d outside the pack", o)
			}
		}
	})
}

func FuzzEntryHeader(f *testing.F) {
	f.Add(encHeader(3, 1000))
	f.Add(append(encHeader(6, 10), encOfs(300)...))
	f.Add(append(encHeader(7, 10), make([]byte, 20)...))
	f.Add([]byte{0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := parseEntryHeader(b)
		if err == nil && (h.n <= 0 || h.n > len(b)) {
			t.Fatalf("header length %d of %d bytes", h.n, len(b))
		}
	})
}

func FuzzLooseDecode(f *testing.F) {
	f.Add(zbytes(looseRaw("blob", []byte("hello"))), false)
	f.Add(looseRaw("tree", nil), true)
	f.Add([]byte("blob 5\x00hello"), true)
	f.Add([]byte("blob 99999999999\x00"), true)
	s := &Store{lim: fuzzLimits}
	f.Fuzz(func(t *testing.T, data []byte, compress bool) {
		if compress {
			data = zbytes(data)
		}
		var id packfile.ID
		b := &budget{left: s.lim.MaxInflateBytes}
		// header only: never needs the id
		s.decodeLoose(context.Background(), bytes.NewReader(data), id, 1<<20, b, true)
		// whole object, with the id it would have if it were valid
		b = &budget{left: s.lim.MaxInflateBytes}
		ty, body, err := s.decodeLoose(context.Background(), bytes.NewReader(data), id, 1<<20, b, false)
		if err == nil {
			t.Fatalf("accepted an object %v of %d bytes under the zero id", ty, len(body))
		}
	})
}

func FuzzPackEntry(f *testing.F) {
	base := []byte("fuzz base content")
	valid := append(encHeader(3, uint64(len(base))), zbytes(base)...)
	f.Add(valid)
	d := insertDelta(3, []byte("abc"))
	f.Add(append(append(encHeader(6, uint64(len(d))), encOfs(5)...), zbytes(d)...))
	f.Add(append(append(encHeader(7, uint64(len(d))), make([]byte, 20)...), zbytes(d)...))
	dir := f.TempDir()
	objects := filepath.Join(dir, "objects")
	os.MkdirAll(filepath.Join(objects, "pack"), 0o755)
	id := packfile.ID{0x42}
	f.Fuzz(func(t *testing.T, entry []byte) {
		if len(entry) == 0 || len(entry) > 1<<16 {
			return
		}
		pk := append([]byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01"), entry...)
		pk = append(pk, make([]byte, 20)...)
		name := filepath.Join(objects, "pack", "pack-f")
		os.WriteFile(name+".pack", pk, 0o644)
		os.WriteFile(name+".idx", buildIdx([]packfile.ID{id}, []int64{12}, make([]byte, 20)), 0o644)
		s, err := Open(objects, fuzzLimits)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.Type(context.Background(), id)
		s.Read(context.Background(), id, 1<<20)
	})
}
