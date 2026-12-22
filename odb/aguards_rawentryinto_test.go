package odb

import (
	"bytes"
	"context"
	"io"
	"testing"
)

// RawEntryInto reads the same bytes as RawEntry, an empty entry once closed,
// and allocates nothing.
func TestRawEntryInto(t *testing.T) {
	dir, ids, _ := handPack(t)
	s := mustOpen(t, dir, Limits{})
	e, err := s.Locate(context.Background(), ids[1])
	must(t, err)
	want := readAll(t, e.RawEntry())
	if len(want) == 0 {
		t.Fatal("the entry reads nothing")
	}
	var sec io.SectionReader
	e.RawEntryInto(&sec)
	if got := readAll(t, &sec); !bytes.Equal(got, want) {
		t.Fatalf("RawEntryInto read %d bytes, RawEntry %d", len(got), len(want))
	}
	if n := testing.AllocsPerRun(50, func() { e.RawEntryInto(&sec) }); n != 0 {
		t.Errorf("RawEntryInto allocates %v times", n)
	}
	must(t, e.Close())
	noPanic(t, "RawEntryInto after Close", func() {
		e.RawEntryInto(&sec)
		if n := len(readAll(t, &sec)); n != 0 {
			t.Errorf("RawEntryInto after Close has %d bytes", n)
		}
	})
}
