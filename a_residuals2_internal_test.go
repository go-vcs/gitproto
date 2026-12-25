package gitproto

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-vcs/gitproto/objects"
)

// The defaults that size what the check holds in memory leave a 32-bit process
// room: a version 4 index expands about 61 times, so the budget cannot be 4 GiB
// of a 2 GiB address space.
func TestDefaultBoundsByWidth(t *testing.T) {
	for _, c := range []struct {
		bits int
		want worktreeBounds
	}{
		{32, worktreeBounds{treeWork: 64 << 20, indexBytes: 32 << 20, totalBytes: 256 << 20}},
		{64, worktreeBounds{treeWork: 512 << 20, indexBytes: 1 << 30, totalBytes: 4 << 30}},
	} {
		if got := defaultBoundsFor(c.bits); got != c.want {
			t.Errorf("%d-bit defaults = %+v, want %+v", c.bits, got, c.want)
		}
	}
	if got, want := defaultBounds(), defaultBoundsFor(strconv.IntSize); got != want {
		t.Errorf("defaultBounds() = %+v, want the %d-bit ones %+v", got, strconv.IntSize, want)
	}
	o := WorktreeOptions{}.withDefaults()
	d := defaultBounds()
	if o.MaxTreeWork != d.treeWork || o.MaxIndexBytes != d.indexBytes || o.MaxTotalBytes != d.totalBytes {
		t.Errorf("withDefaults gave %d %d %d, want %+v", o.MaxTreeWork, o.MaxIndexBytes, o.MaxTotalBytes, d)
	}
	// a set bound is kept
	o = WorktreeOptions{MaxTreeWork: 7, MaxIndexBytes: 8, MaxTotalBytes: 9}.withDefaults()
	if o.MaxTreeWork != 7 || o.MaxIndexBytes != 8 || o.MaxTotalBytes != 9 {
		t.Errorf("set bounds changed: %d %d %d", o.MaxTreeWork, o.MaxIndexBytes, o.MaxTotalBytes)
	}
	// On a 32-bit build the 32-bit total must fit the address space with room
	// for the expansion of what is read.
	if b := defaultBoundsFor(32); b.totalBytes > 1<<29 || b.indexBytes*2 > b.totalBytes {
		t.Errorf("32-bit defaults are too large: %+v", b)
	}
}

// A decoded tree is charged one entry's cost per entry and the bytes of every
// name.
func TestDecodedTreeCost(t *testing.T) {
	if got := decodedTreeCost(nil); got != 0 {
		t.Errorf("no entries cost %d", got)
	}
	es := []objects.Entry{{Name: "a"}, {Name: "bcd"}}
	if got, want := decodedTreeCost(es), int64(2*decodedEntryCost+1+3); got != want {
		t.Errorf("two entries cost %d, want %d", got, want)
	}
	if decodedEntryCost != 64 {
		t.Errorf("decodedEntryCost = %d, want 64", decodedEntryCost)
	}
}

func TestParseGitfile(t *testing.T) {
	// root carries the volume a path rooted on no drive is given on Windows.
	root := filepath.VolumeName(os.TempDir()) + string(filepath.Separator)
	dir := filepath.Join(root, "w", "sub")
	abs := filepath.Join(root, "g", "x")
	for _, c := range []struct {
		name, in, want string
		ok             bool
	}{
		{"relative", "gitdir: ../.git/modules/x\n", filepath.Join(root, "w", ".git", "modules", "x"), true},
		{"absolute", "gitdir: " + abs + "\n", abs, true},
		{"rooted on no drive", "gitdir: /g/x\n", abs, true},
		{"rooted, native separators", "gitdir: " + filepath.FromSlash("/g/x"), abs, true},
		{"no newline", "gitdir: " + abs, abs, true},
		{"crlf", "gitdir: " + abs + "\r\n", abs, true},
		{"no prefix", abs + "\n", "", false},
		{"relative without prefix", "../.git/modules/x\n", "", false},
		{"prefix without space", "gitdir:" + abs + "\n", "", false},
		{"upper case prefix", "GITDIR: " + abs + "\n", "", false},
		{"empty", "", "", false},
		{"prefix only", "gitdir: \n", "", false},
		{"nul", "gitdir: " + abs + "\x00/x\n", "", false},
		{"embedded newline", "gitdir: a\nb", "", false},
		{"embedded carriage return", "gitdir: a\rb", "", false},
	} {
		got, err := parseGitfile([]byte(c.in), dir)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%s: parseGitfile(%q) = %q, %v; want %q ok=%v", c.name, c.in, got, err, c.want, c.ok)
		}
	}
	// The wording of the refusal names the missing prefix.
	if _, err := parseGitfile([]byte("../x\n"), dir); err == nil || !strings.Contains(err.Error(), `"gitdir: " prefix`) {
		t.Errorf("a gitfile with no prefix was refused with %v", err)
	}
}

func FuzzParseGitfile(f *testing.F) {
	f.Add([]byte("gitdir: ../.git/modules/x\n"), "/w/sub")
	f.Add([]byte("gitdir: /abs\r\n"), "/")
	f.Add([]byte("../x\n"), "/w")
	f.Add([]byte("gitdir: a\x00b"), "/w")
	f.Add([]byte(""), "")
	f.Fuzz(func(t *testing.T, b []byte, dir string) {
		if strings.ContainsRune(dir, 0) {
			t.Skip("dir is a path of ours, an open of which has already succeeded")
		}
		got, err := parseGitfile(b, dir)
		if err != nil {
			if got != "" {
				t.Fatalf("path %q with an error %v", got, err)
			}
			return
		}
		if !bytes.HasPrefix(b, []byte("gitdir: ")) {
			t.Fatalf("%q accepted without the prefix", b)
		}
		if strings.ContainsRune(got, 0) || got == "" || filepath.Clean(got) != got {
			t.Fatalf("path %q is not a clean non-empty path", got)
		}
	})
}

func FuzzValidIndexPath(f *testing.F) {
	for _, s := range []string{"a/b", "a//b", "/a", "a/", ".", "..", "a/../b", ".git/x", "a/.GIT", "a/.git.", "git~1/x", "", strings.Repeat("a/", 300)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		if validIndexPath(p) != nil {
			return
		}
		comps := strings.Split(p, "/")
		if len(comps) > maxTreeDepth+1 {
			t.Fatalf("%d components accepted", len(comps))
		}
		for _, c := range comps {
			if c == "" || c == "." || c == ".." || strings.EqualFold(c, ".git") {
				t.Fatalf("path %q accepted with component %q", p, c)
			}
		}
	})
}

func FuzzFoldPath(f *testing.F) {
	for _, s := range []string{"README", "a/B", "a\u200cb", "\ufeffx", "\u202ey", "İ", "Ⱥ", "\xff\xfe", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got := foldPath(p)
		if len(got) > 3*len(p) {
			t.Fatalf("%q grew to %q", p, got)
		}
		for _, r := range got {
			if r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x206a && r <= 0x206f || r == 0xfeff {
				t.Fatalf("%q kept the ignorable %U in %q", p, r, got)
			}
		}
		if utf8.ValidString(p) && !utf8.ValidString(got) {
			t.Fatalf("%q folded to the invalid %q", p, got)
		}
		if ascii(p) && got != strings.ToLower(p) {
			t.Fatalf("%q folded to %q", p, got)
		}
	})
}

func ascii(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func TestFoldPathAndValidIndexPathByValue(t *testing.T) {
	if got := foldPath("Dir/FILE\u200c.TXT\ufeff"); got != "dir/file.txt" {
		t.Errorf("foldPath = %q", got)
	}
	for _, p := range []string{"a", "a/b", "a/b.c"} {
		if err := validIndexPath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	for _, p := range []string{"", "/a", "a/", "a//b", "a/./b", "a/../b", ".git/x", "A/.GIT", strings.Repeat("a/", maxTreeDepth+1) + "a"} {
		if err := validIndexPath(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	if err := validIndexPath(strings.Repeat("a/", maxTreeDepth) + "a"); err != nil {
		t.Errorf("a path of %d components refused: %v", maxTreeDepth+1, err)
	}
}
