package index

import (
	"fmt"
	"strings"
	"testing"
)

// longPaths is n entries whose paths are plen bytes each, in order.
func longPaths(n, plen int) []Entry {
	es := make([]Entry, n)
	for i := range es {
		p := fmt.Sprintf("%06d", i) + strings.Repeat("x", plen-6)
		es[i] = Entry{Path: p, Mode: 0o100644}
	}
	return es
}

// held is what Parse charges for a result: a fixed cost per entry plus its path.
func held(es []Entry) int64 {
	var n int64
	for _, e := range es {
		n += EntryOverhead + int64(len(e.Path))
	}
	return n
}

func TestParseChargesTheDecodedEntries(t *testing.T) {
	const n, plen = 64, 1000
	es := longPaths(n, plen)
	for _, ver := range []int{2, 3, 4} {
		data := build(ver, es)
		got, err := Parse(data, Limits{MaxBytes: held(es)})
		if err != nil || len(got) != n {
			t.Fatalf("v%d: exactly the held bytes must be accepted: %v", ver, err)
		}
		// one byte short: the last path is the one refused
		_, err = Parse(data, Limits{MaxBytes: held(es) - 1})
		if err == nil || !strings.Contains(err.Error(), "the entries hold more than") {
			t.Fatalf("v%d: path bytes are not charged: %v", ver, err)
		}
		// less than the fixed cost of the entries: refused before any is allocated
		_, err = Parse(data, Limits{MaxBytes: n*EntryOverhead - 1})
		if err == nil || !strings.Contains(err.Error(), "entries would hold more than") {
			t.Fatalf("v%d: the entry table is not charged: %v", ver, err)
		}
	}
}

func TestParseDefaultsTheByteBound(t *testing.T) {
	es := longPaths(8, 100)
	if _, err := Parse(build(4, es), Limits{}); err != nil {
		t.Fatalf("the default bound refused a small index: %v", err)
	}
	if _, err := Parse(build(4, es), Limits{MaxBytes: -1}); err != nil {
		t.Fatalf("a negative bound must fall back to the default: %v", err)
	}
}
