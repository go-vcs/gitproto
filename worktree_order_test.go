// SPDX-License-Identifier: BSD-3-Clause

package gitproto_test

import (
	"slices"
	"testing"

	"github.com/go-vcs/gitproto"
)

// Differences is capped, so the paths it keeps must not depend on the order a
// map happens to be walked in: the removed paths are listed in sorted order.
func TestWorktreeRemovedPathsAreListedInOrder(t *testing.T) {
	dir := newEmptyRepo(t)
	f := putObj(t, dir, "blob", []byte("1"))
	var es []treeEnt
	for _, n := range []string{"h", "c", "f", "a", "g", "b", "e", "d"} {
		es = append(es, treeEnt{"100644", n, f})
	}
	slices.SortFunc(es, func(a, b treeEnt) int {
		if a.name < b.name {
			return -1
		}
		return 1
	})
	commitRoot(t, dir, putObj(t, dir, "tree", treeBytes(t, es)))
	want := []string{"a", "b", "c"}
	for i := 0; i < 50; i++ {
		st, err := wtCheck(t, dir, gitproto.WorktreeOptions{MaxDifferences: 3})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range st.Differences {
			got = append(got, d.Path)
		}
		if !slices.Equal(got, want) || !st.Truncated {
			t.Fatalf("run %d: differences %q truncated=%v, want %q truncated", i, got, st.Truncated, want)
		}
	}
}
