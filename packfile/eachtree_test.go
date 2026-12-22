package packfile

import (
	"errors"
	"fmt"
	"testing"
)

func eachLinks(data []byte, max int) ([]Link, error) {
	var got []Link
	err := EachTreeLink(data, max, func(l Link) error {
		got = append(got, l)
		return nil
	})
	return got, err
}

func treeSeed(entries ...string) []byte {
	var b []byte
	for i, e := range entries {
		b = append(b, e...)
		b = append(b, 0)
		id := make([]byte, 20)
		id[0] = byte(i + 1)
		b = append(b, id...)
	}
	return b
}

// checkEachAgainstParse is the property: EachTreeLink finds the links
// ParseObject does, in order, and refuses a tree for the same reason. A tree
// that ParseObject refuses may have given its earlier links first, and then
// they are a prefix of what the parse found before the fault.
func checkEachAgainstParse(t *testing.T, data []byte, max int) {
	t.Helper()
	want, werr := parseObject(Tree, data, max)
	got, gerr := eachLinks(data, max)
	if (werr == nil) != (gerr == nil) {
		t.Fatalf("errors disagree: ParseObject %v, EachTreeLink %v", werr, gerr)
	}
	if werr != nil {
		if werr.Error() != gerr.Error() {
			t.Fatalf("errors differ: %q vs %q", werr, gerr)
		}
		if errors.Is(werr, ErrLimit) != errors.Is(gerr, ErrLimit) {
			t.Fatal("limit errors disagree")
		}
		if len(got) > max {
			t.Fatalf("%d links given past the bound %d", len(got), max)
		}
		return
	}
	if len(got) != len(want) {
		t.Fatalf("%d links, ParseObject gave %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("link %d: %v, ParseObject gave %v", i, got[i], want[i])
		}
	}
}

func FuzzEachTreeLink(f *testing.F) {
	f.Add(treeSeed("100644 a"), uint8(8))
	f.Add(treeSeed("100644 a", "100755 b", "40000 c", "160000 d", "120000 e"), uint8(8))
	f.Add(treeSeed("100644 a", "100644 b", "100644 c"), uint8(2))
	f.Add(treeSeed("100644 a", "100644 a"), uint8(8))
	f.Add(append(treeSeed("100644 a"), 'x'), uint8(8))
	f.Add([]byte{}, uint8(0))
	f.Fuzz(func(t *testing.T, data []byte, max uint8) {
		checkEachAgainstParse(t, data, int(max))
		checkEachAgainstParse(t, data, 1<<30)
	})
}

func TestEachTreeLinkMatchesParseObject(t *testing.T) {
	trees := [][]byte{
		nil,
		treeSeed("100644 a"),
		treeSeed("100644 a", "100755 b", "40000 c", "160000 d", "120000 e"),
		treeSeed("100644 a", "100644 a"),
		treeSeed("100644 b", "100644 a"),
		treeSeed("100644 .git"),
		append(treeSeed("100644 a"), "10064"...),
	}
	for i, tr := range trees {
		for _, max := range []int{0, 1, 2, 3, 100} {
			t.Run(fmt.Sprintf("tree%d/max%d", i, max), func(t *testing.T) {
				checkEachAgainstParse(t, tr, max)
			})
		}
	}
}

// The bound is on the links given: the link that crosses max is refused before
// fn sees it, and an error of fn stops the parse and comes back as it is.
func TestEachTreeLinkBoundAndCallbackError(t *testing.T) {
	tr := treeSeed("100644 a", "100644 b", "100644 c")
	got, err := eachLinks(tr, 2)
	if !errors.Is(err, ErrLimit) || len(got) != 2 {
		t.Fatalf("max 2: %d links, err %v, want 2 and ErrLimit", len(got), err)
	}
	got, err = eachLinks(tr, 3)
	if err != nil || len(got) != 3 {
		t.Fatalf("max 3: %d links, err %v, want 3 and nil", len(got), err)
	}
	stop := errors.New("stop")
	n := 0
	err = EachTreeLink(tr, 10, func(Link) error {
		n++
		if n == 2 {
			return stop
		}
		return nil
	})
	if err != stop || n != 2 {
		t.Fatalf("callback error: %v after %d links, want stop after 2", err, n)
	}
}

func TestEachTreeLinkAllocatesNothingPerEntry(t *testing.T) {
	var entries []string
	for i := 0; i < 200; i++ {
		entries = append(entries, fmt.Sprintf("100644 f%04d", i))
	}
	tr := treeSeed(entries...)
	n := 0
	allocs := testing.AllocsPerRun(20, func() {
		n = 0
		if err := EachTreeLink(tr, 1<<20, func(Link) error { n++; return nil }); err != nil {
			t.Fatal(err)
		}
	})
	if n != 200 {
		t.Fatalf("%d links", n)
	}
	if allocs > 10 {
		t.Fatalf("%v allocations for 200 entries, want a constant few", allocs)
	}
}
