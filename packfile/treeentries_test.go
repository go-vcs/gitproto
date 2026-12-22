package packfile

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

func entriesTree(n int) []byte {
	var b bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "100644 f%05d\x00", i)
		b.Write(bytes.Repeat([]byte{byte(i), 1}, 10))
	}
	return b.Bytes()
}

// A tree is parsed into one slice of exactly its size: the links of a large
// tree are not grown by doubling, which zeroed and copied them several times.
func TestParseObjectSizesTheLinksOfATree(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 1000} {
		data := entriesTree(n)
		if got := treeEntries(data); got != n {
			t.Fatalf("treeEntries of %d entries = %d", n, got)
		}
		links, err := ParseObject(Tree, data)
		if err != nil {
			t.Fatalf("%d entries: %v", n, err)
		}
		if len(links) != n || cap(links) != n {
			t.Fatalf("%d entries: len %d cap %d", n, len(links), cap(links))
		}
	}
}

// The count trusts nothing: a truncated or hostile tree only gives a capacity,
// and the parser still refuses it.
func TestTreeEntriesCountsOnlyWholeEntries(t *testing.T) {
	data := entriesTree(3)
	if got := treeEntries(data[:len(data)-1]); got != 2 {
		t.Fatalf("a short id still counted: %d", got)
	}
	if got := treeEntries([]byte("no nul here")); got != 0 {
		t.Fatalf("no NUL counted %d", got)
	}
	if _, err := ParseObject(Tree, data[:len(data)-1]); err == nil {
		t.Fatal("a truncated tree was accepted")
	}
}

// The capacity is bounded by max: a tree over the limit is refused, not
// allocated at its full size first.
func TestParseObjectBoundsTheLinksOfATreeByMax(t *testing.T) {
	data := entriesTree(1000)
	var links []Link
	allocs := testing.AllocsPerRun(5, func() {
		var err error
		links, err = parseObject(Tree, data, 10)
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("err = %v", err)
		}
	})
	if links != nil {
		t.Fatal("links returned with the error")
	}
	var ms1, ms2 testingMem
	ms1.read()
	for i := 0; i < 50; i++ {
		_, _ = parseObject(Tree, data, 10)
	}
	ms2.read()
	if per := (ms2.bytes - ms1.bytes) / 50; per > 4096 {
		t.Fatalf("%d bytes allocated for a tree refused at 10 links (%v allocs)", per, allocs)
	}
}
