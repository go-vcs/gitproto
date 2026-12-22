package gitproto_test

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
)

// TestNativePackSizeStaysWithinGit asserts the size contract of the native
// writer (design: git x 1.02) on a repacked repository whose history is stored
// as real deltas, asked for every ref: each entry is then reused as git stored
// it, so the pack is git's own size to within the header and trailer bytes.
func TestNativePackSizeStaysWithinGit(t *testing.T) {
	f := newFixture(t)
	var lines []string
	for i := 0; i < 400; i++ {
		lines = append(lines, fmt.Sprintf("line %d: %s", i, strings.Repeat("abcdefgh"[i%8:], 4)))
	}
	for c := 0; c < 40; c++ {
		lines[(c*37)%len(lines)] = fmt.Sprintf("edited in commit %d", c)
		write(t, filepath.Join(f.Work, "big.txt"), strings.Join(lines, "\n")+"\n")
		git(t, f.Work, "add", "big.txt")
		git(t, f.Work, "commit", "-q", "-m", fmt.Sprintf("c%d", c))
	}
	git(t, f.Work, "push", "-q", f.Bare, "main", "topic")
	npRepack(t, f)

	// The fixture really holds deltas: the pack is far below the raw content.
	raw := 41 * len(strings.Join(lines, "\n"))
	if n := packBytes(t, f.Bare); n*4 > raw {
		t.Fatalf("repacked pack is %d bytes of %d raw: the fixture has no real deltas", n, raw)
	}

	tips := map[string]bool{}
	for _, l := range strings.Fields(git(t, f.Bare, "for-each-ref", "--format=%(objectname)")) {
		tips[l] = true
	}
	var wants []string
	for id := range tips {
		wants = append(wants, id)
	}
	sort.Strings(wants)
	req := gitproto.PackRequest{Wants: wants, OfsDelta: true}

	native, err := npWrite(f.repo(), req)
	if err != nil {
		t.Fatal(err)
	}
	oracle := npGitPack(t, f.Bare, req)
	if limit := len(oracle) + len(oracle)/50; len(native) > limit {
		t.Fatalf("native pack is %d bytes, git's is %d: over the git x 1.02 target (%d)", len(native), len(oracle), limit)
	}
}

// packBytes is the size of the pack files of a bare repository.
func packBytes(t *testing.T, dir string) int {
	t.Helper()
	var n int
	out := git(t, dir, "count-objects", "-v")
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(l, "size-pack: "); ok {
			var kb int
			if _, err := fmt.Sscan(v, &kb); err != nil {
				t.Fatal(err)
			}
			n = kb * 1024
		}
	}
	return n
}
