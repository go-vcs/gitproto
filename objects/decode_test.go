package objects

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func gitOut(t testing.TB, dir string, stdin []byte, env []string, args ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed: the oracle tests need it")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), append([]string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}, env...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, errb.String())
	}
	return out.Bytes()
}

type rawObject struct {
	id   string
	typ  string
	data []byte
}

// readAll runs `git cat-file --batch-all-objects --batch` (git-cat-file(1),
// BATCH OUTPUT: "<oid> SP <type> SP <size> LF <contents> LF").
func readAll(t testing.TB, dir string) []rawObject {
	out := gitOut(t, dir, nil, nil, "cat-file", "--batch-all-objects", "--batch")
	r := bufio.NewReader(bytes.NewReader(out))
	var objs []rawObject
	for {
		line, err := r.ReadString('\n')
		if err == io.EOF {
			return objs
		}
		if err != nil {
			t.Fatal(err)
		}
		f := strings.Fields(line)
		n, _ := strconv.Atoi(f[2])
		data := make([]byte, n+1)
		if _, err := io.ReadFull(r, data); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, rawObject{f[0], f[1], data[:n]})
	}
}

// prTree renders a tree the way `git cat-file -p` does.
func prTree(tr *TreeObject) string {
	var sb strings.Builder
	for _, e := range tr.Entries {
		typ := "blob"
		switch {
		case e.Mode.IsDir():
			typ = "tree"
		case e.Mode.IsSubmodule():
			typ = "commit"
		}
		fmt.Fprintf(&sb, "%06o %s %s\t%s\n", uint32(e.Mode), typ, e.ID, e.Name)
	}
	return sb.String()
}

func checkAgainstGit(t *testing.T, dir string, objs []rawObject, sample int) (counts map[string]int) {
	counts = map[string]int{}
	for _, o := range objs {
		ty := map[string]Type{"commit": Commit, "tree": Tree, "blob": Blob, "tag": Tag}[o.typ]
		id, err := ComputeHash(SHA1, ty, o.data)
		if err != nil || id.String() != o.id {
			t.Fatalf("ComputeHash(%s %s) = %v, %v", o.typ, o.id, id, err)
		}
		counts[o.typ]++
		if counts[o.typ] > sample && o.typ != "tag" {
			continue
		}
		switch o.typ {
		case "commit":
			c, err := DecodeCommit(o.data)
			if err != nil {
				t.Fatalf("commit %s: %v", o.id, err)
			}
			if got := mustEncode(t, c); !bytes.Equal(got, o.data) {
				t.Fatalf("commit %s: Encode differs from the object\n%q\n%q", o.id, got, o.data)
			}
			// cat-file -p of a commit is its content.
			if p := gitOut(t, dir, nil, nil, "cat-file", "-p", o.id); !bytes.Equal(p, o.data) {
				t.Fatalf("commit %s: differs from cat-file -p", o.id)
			}
		case "tag":
			tg, err := DecodeTag(o.data)
			if err != nil {
				t.Fatalf("tag %s: %v", o.id, err)
			}
			if got := mustEncode(t, tg); !bytes.Equal(got, o.data) {
				t.Fatalf("tag %s: Encode differs\n%q\n%q", o.id, got, o.data)
			}
			if p := gitOut(t, dir, nil, nil, "cat-file", "-p", o.id); !bytes.Equal(p, o.data) {
				t.Fatalf("tag %s: differs from cat-file -p", o.id)
			}
		case "tree":
			tr, err := DecodeTree(o.data)
			if err != nil {
				t.Fatalf("tree %s: %v", o.id, err)
			}
			if got := mustEncode(t, tr); !bytes.Equal(got, o.data) {
				t.Fatalf("tree %s: Encode differs", o.id)
			}
			if p := gitOut(t, dir, nil, nil, "cat-file", "-p", o.id); string(p) != prTree(tr) {
				t.Fatalf("tree %s: differs from cat-file -p\n%s\n%s", o.id, p, prTree(tr))
			}
		}
	}
	return counts
}

// TestOracleThisRepository decodes the objects of the checkout this test runs
// in and compares them with git.
func TestOracleThisRepository(t *testing.T) {
	objs := readAll(t, ".")
	counts := checkAgainstGit(t, ".", objs, 60)
	if counts["commit"] == 0 || counts["tree"] == 0 || counts["blob"] == 0 {
		t.Fatalf("the repository has too few objects to be an oracle: %v", counts)
	}
}

// synthetic builds a repository with the shapes a real one rarely has.
func TestOracleSyntheticRepository(t *testing.T) {
	dir := t.TempDir()
	gitOut(t, dir, nil, nil, "init", "-q")
	write := func(name, content string) {
		if err := os.MkdirAll(dir+"/"+name[:max(strings.LastIndex(name, "/"), 0)], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "a\n")
	write("sub/b.txt", "b\n")
	write("sub/c d.txt", "weird name\n")
	gitOut(t, dir, nil, nil, "add", ".")
	if err := os.Chmod(dir+"/a.txt", 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, nil, nil, "add", "a.txt")
	env := func(date string) []string {
		return []string{"GIT_AUTHOR_NAME=A U Thor", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=C O Mitter", "GIT_COMMITTER_EMAIL=c@example.com",
			"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}
	}
	gitOut(t, dir, nil, env("1465981137 -0130"), "commit", "-q", "-m", "first\n\nbody")
	gitOut(t, dir, nil, env("1465981138 +0000"), "commit", "-q", "--allow-empty", "-m", "second")
	gitOut(t, dir, nil, env("1465981139 +0530"), "tag", "-a", "-m", "annotated\n\nmessage", "v1")
	// Hand-made objects: gpgsig, mergetag and encoding headers, and an old
	// tag with no tagger.
	tree := strings.TrimSpace(string(gitOut(t, dir, nil, nil, "rev-parse", "HEAD^{tree}")))
	parent := strings.TrimSpace(string(gitOut(t, dir, nil, nil, "rev-parse", "HEAD")))
	commit := "tree " + tree + "\nparent " + parent + "\nauthor A U Thor <a@example.com> 1465981137 +0000\ncommitter C O Mitter <c@example.com> 1465981137 -0000\n" +
		"encoding ISO-8859-1\ngpgsig -----BEGIN PGP SIGNATURE-----\n Version: GnuPG v1\n \n iQEcBAAB\n -----END PGP SIGNATURE-----\n" +
		"mergetag object " + parent + "\n type commit\n tag v0\n \n tag message\n\nsigned commit\n\nbody\n"
	cid := strings.TrimSpace(string(gitOut(t, dir, []byte(commit), nil, "hash-object", "-t", "commit", "-w", "--stdin", "--literally")))
	oldTag := "object " + parent + "\ntype commit\ntag ancient\n\nno tagger\n-----BEGIN PGP SIGNATURE-----\n\nxyz\n-----END PGP SIGNATURE-----\n"
	gitOut(t, dir, []byte(oldTag), nil, "hash-object", "-t", "tag", "-w", "--stdin", "--literally")
	_ = cid

	objs := readAll(t, dir)
	counts := checkAgainstGit(t, dir, objs, 100)
	if counts["tag"] != 2 || counts["commit"] != 3 {
		t.Fatalf("counts = %v", counts)
	}
	c, err := DecodeCommit([]byte(commit))
	if err != nil {
		t.Fatal(err)
	}
	if c.Committer.TZ != "-0000" || c.Committer.OffsetSeconds() != 0 {
		t.Fatalf("tz = %q", c.Committer.TZ)
	}
	if v, _ := c.Header("encoding"); v != "ISO-8859-1" {
		t.Fatalf("encoding = %q", v)
	}
	if sig := c.GPGSig(); !strings.HasPrefix(sig, "-----BEGIN PGP SIGNATURE-----\nVersion: GnuPG v1\n\niQEcBAAB\n") {
		t.Fatalf("gpgsig = %q", sig)
	}
	if mt, ok := c.Header("mergetag"); !ok || !strings.Contains(mt, "\ntag v0\n\ntag message") {
		t.Fatalf("mergetag = %q", mt)
	}
	if c.Message != "signed commit\n\nbody\n" || len(c.Parents) != 1 {
		t.Fatalf("message = %q", c.Message)
	}
	tg, err := DecodeTag([]byte(oldTag))
	if err != nil || tg.Tagger != nil || tg.Name != "ancient" || tg.Message != "no tagger\n" || !strings.HasPrefix(tg.Signature, "-----BEGIN PGP") || tg.TargetType != Commit {
		t.Fatalf("old tag = %+v, %v", tg, err)
	}
}

func TestOffsetSeconds(t *testing.T) {
	for tz, want := range map[string]int{"+0000": 0, "-0000": 0, "-0130": -5400, "+0530": 19800, "+1400": 50400, "": 0} {
		if got := (Signature{TZ: tz}).OffsetSeconds(); got != want {
			t.Errorf("%q: %d, want %d", tz, got, want)
		}
	}
}

func TestModes(t *testing.T) {
	tree := func(mode, name string) []byte {
		return append([]byte(mode+" "+name+"\x00"), make([]byte, 20)...)
	}
	for mode, want := range map[string]Mode{"100644": ModeRegular, "100755": ModeExecutable, "100664": ModeDeprecated, "40000": ModeDir, "120000": ModeSymlink, "160000": ModeSubmodule} {
		tr, err := DecodeTree(tree(mode, "x"))
		if err != nil || tr.Entries[0].Mode != want {
			t.Errorf("%s: %v %v", mode, tr, err)
		}
	}
	for _, mode := range []string{"", "8", "100644x", "10000000", "010000", "140000", "60000", "100694", "00000040000", "10064x", "10100644", "10000100644", "40000100644", "400000100644"} {
		if _, err := DecodeTree(tree(mode, "x")); !errors.Is(err, ErrCorrupt) {
			t.Errorf("mode %q: err = %v", mode, err)
		}
	}
	// Zero-padded modes are what git reads and Encode would not write.
	for _, mode := range []string{"040000", "0100644", "0040000"} {
		if _, err := DecodeTree(tree(mode, "x")); !errors.Is(err, ErrNonCanonical) || !errors.Is(err, ErrCorrupt) {
			t.Errorf("mode %q: err = %v", mode, err)
		}
	}
	for m, want := range map[Mode]Mode{ModeDeprecated: ModeRegular, 0o100600: ModeRegular, 0o100775: ModeExecutable, ModeDir: ModeDir, ModeSymlink: ModeSymlink, ModeSubmodule: ModeSubmodule, 0o010000: 0o010000} {
		if got := m.Canonical(); got != want {
			t.Errorf("Canonical(%o) = %o, want %o", m, got, want)
		}
	}
	if !ModeDir.IsDir() || ModeRegular.IsDir() || !ModeSubmodule.IsSubmodule() || ModeDir.IsSubmodule() {
		t.Error("IsDir / IsSubmodule")
	}
	if !ModeSubmodule.IsGitlink() || ModeDir.IsGitlink() || !ModeSymlink.IsSymlink() || ModeRegular.IsSymlink() ||
		!ModeRegular.IsRegular() || !ModeExecutable.IsRegular() || ModeSymlink.IsRegular() || ModeDir.IsRegular() {
		t.Error("IsGitlink / IsSymlink / IsRegular")
	}
	if ModeDir.String() != "40000" {
		t.Error(ModeDir.String())
	}
}

func TestTreeNames(t *testing.T) {
	ent := func(name string) []byte {
		return append([]byte("100644 "+name+"\x00"), make([]byte, 20)...)
	}
	for _, name := range []string{"", ".", "..", "a/b", "/", "a\x00b"} {
		if _, err := DecodeTree(ent(name)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("name %q: err = %v", name, err)
		}
	}
	// "a\x00b" cut at the NUL leaves a truncated entry: also corrupt.
	for _, name := range []string{"a", "...", ".git", "a b", "é"} {
		if _, err := DecodeTree(ent(name)); err != nil {
			t.Errorf("name %q: %v", name, err)
		}
	}
	for _, bad := range [][]byte{[]byte("100644"), []byte("100644 a"), []byte("100644 a\x00short"), append(ent("a"), 'x')} {
		if _, err := DecodeTree(bad); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestCommitRefusals(t *testing.T) {
	id := strings.Repeat("a", 40)
	ok := "tree " + id + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\n\nmsg"
	if _, err := DecodeCommit([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{
		"empty":           "",
		"no tree":         "author A <a> 1 +0000\n",
		"bad tree":        "tree xyz\n",
		"upper tree":      "tree " + strings.ToUpper(id) + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\n\n",
		"bare tree id":    id + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\n\n",
		"bad parent":      "tree " + id + "\nparent zz\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\n\n",
		"bad committer":   "tree " + id + "\nauthor A <a> 1 +0000\ncommitter C c 2 +0100\n\n",
		"author prefix":   "tree " + id + "\nxauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\n\n",
		"committer pref":  "tree " + id + "\nauthor A <a> 1 +0000\nxcommitter C <c> 2 +0100\n\n",
		"date plus":       "tree " + id + "\nauthor A <a> +1 +0000\ncommitter C <c> 2 +0100\n\n",
		"date minus":      "tree " + id + "\nauthor A <a> -1 +0000\ncommitter C <c> 2 +0100\n\n",
		"last hdr no LF":  "tree " + id + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\nk v",
		"no author":       "tree " + id + "\n\nmsg",
		"no committer":    "tree " + id + "\nauthor A <a> 1 +0000\n\nmsg",
		"author no lt":    "tree " + id + "\nauthor A a> 1 +0000\ncommitter C <c> 2 +0100\n",
		"author no gt":    "tree " + id + "\nauthor A <a 1 +0000\ncommitter C <c> 2 +0100\n",
		"no space lt":     "tree " + id + "\nauthor A<a> 1 +0000\ncommitter C <c> 2 +0100\n",
		"gt in name":      "tree " + id + "\nauthor A> <a> 1 +0000\ncommitter C <c> 2 +0100\n",
		"lt in email":     "tree " + id + "\nauthor A <a<> 1 +0000\ncommitter C <c> 2 +0100\n",
		"no date":         "tree " + id + "\nauthor A <a>\ncommitter C <c> 2 +0100\n",
		"no date space":   "tree " + id + "\nauthor A <a>1 +0000\ncommitter C <c> 2 +0100\n",
		"empty date":      "tree " + id + "\nauthor A <a>  +0000\ncommitter C <c> 2 +0100\n",
		"date letters":    "tree " + id + "\nauthor A <a> 1x +0000\ncommitter C <c> 2 +0100\n",
		"date overflow":   "tree " + id + "\nauthor A <a> 99999999999999999999 +0000\ncommitter C <c> 2 +0100\n",
		"date int64":      "tree " + id + "\nauthor A <a> 9999999999999999999 +0000\ncommitter C <c> 2 +0100\n",
		"no zone":         "tree " + id + "\nauthor A <a> 1\ncommitter C <c> 2 +0100\n",
		"short zone":      "tree " + id + "\nauthor A <a> 1 +000\ncommitter C <c> 2 +0100\n",
		"zone sign":       "tree " + id + "\nauthor A <a> 1 *0000\ncommitter C <c> 2 +0100\n",
		"zone digit":      "tree " + id + "\nauthor A <a> 1 +00a0\ncommitter C <c> 2 +0100\n",
		"header no LF":    ok[:len(ok)-5] + "x y",
		"continuation":    "tree " + id + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\n orphan\n\n",
		"continuation EF": "tree " + id + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0100\nk v\n cont",
	} {
		// The blank line is added so that its absence is not what refuses the
		// object: each case must be refused for the fault it names.
		if strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		if _, err := DecodeCommit([]byte(s)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// An empty name is written " <a>" (one space), and "k " is a header.
	c, err := DecodeCommit([]byte("tree " + id + "\nauthor  <a> 1 +0000\ncommitter  <c> 2 +0100\nk v\n\n"))
	if err != nil || c.Author.Name != "" || c.Committer.Name != "" || c.Message != "" || len(c.Headers) != 1 || c.Headers[0].Key != "k" {
		t.Fatalf("%+v %v", c, err)
	}
	// What git reads but Encode would not write is refused as non-canonical.
	head := "tree " + id + "\nauthor A <a> 1 +0000\ncommitter C <c> 2 +0000\n"
	for name, s := range map[string]string{
		"no blank line":    head + "k v\n",
		"no blank, no hdr": head,
		"no name no space": "tree " + id + "\nauthor <a> 1 +0000\ncommitter C <c> 2 +0000\n\n",
		"zero-padded date": "tree " + id + "\nauthor A <a> 007 +0000\ncommitter C <c> 2 +0000\n\n",
		"key without ' '":  head + "key\n\n",
		"continuation EOF": head + "k v\n cont",
		"header EOF":       head + "k v",
	} {
		if _, err := DecodeCommit([]byte(s)); !errors.Is(err, ErrNonCanonical) || !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// "0" is the date zero, not a padded one.
	if _, err := DecodeCommit([]byte("tree " + id + "\nauthor A <a> 0 +0000\ncommitter C <c> 2 +0000\n\n")); err != nil {
		t.Fatal(err)
	}
}

func mustEncode(t *testing.T, e interface{ Encode() ([]byte, error) }) []byte {
	t.Helper()
	b, err := e.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTagRefusals(t *testing.T) {
	id := strings.Repeat("b", 40)
	base := "object " + id + "\ntype commit\ntag t\n"
	for name, s := range map[string]string{
		"empty":        "",
		"no object":    "type commit\n",
		"bad id":       "object nope\ntype commit\ntag t\n",
		"bare id":      id + "\ntype commit\ntag t\n",
		"type prefix":  "object " + id + "\nxtype commit\ntag t\n",
		"tag prefix":   "object " + id + "\ntype commit\nxtag t\n",
		"no type":      "object " + id + "\n",
		"bad type":     "object " + id + "\ntype thing\ntag t\n",
		"no tag":       "object " + id + "\ntype commit\n",
		"empty tag":    "object " + id + "\ntype commit\ntag \n",
		"control":      "object " + id + "\ntype commit\ntag a\x01b\n",
		"bad tagger":   base + "tagger nobody\n\nmsg",
		"extra header": base + "other x\n\nmsg",
		"no LF header": base + "tagger",
		"bare type":    "object " + id + "\ncommit\ntag t\n\nmsg",
		"no blank":     base,
		"no blank tgr": base + "tagger T <t> 1 +0000\n",
		"no blank EOF": base + "tagger T <t> 1 +0000",
	} {
		// See TestCommitRefusals: the blank line must not be what refuses.
		if strings.HasSuffix(s, "\n") && !strings.HasPrefix(name, "no blank") {
			s += "\n"
		}
		if _, err := DecodeTag([]byte(s)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	for _, s := range []string{base, base + "tagger T <t> 1 +0000\n"} {
		if _, err := DecodeTag([]byte(s)); !errors.Is(err, ErrNonCanonical) {
			t.Errorf("%q: err = %v", s, err)
		}
	}
	for _, s := range []string{base + "\n", base + "\nmsg", base + "tagger T <t> 1 +0000\n\nmsg\n"} {
		if _, err := DecodeTag([]byte(s)); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, typ := range []string{"commit", "tree", "blob", "tag"} {
		tg, err := DecodeTag([]byte("object " + id + "\ntype " + typ + "\ntag t\n\n"))
		if err != nil || tg.TargetType.String() != typ {
			t.Errorf("%s: %v %v", typ, tg, err)
		}
	}
	for _, m := range signatureMarkers {
		tg, err := DecodeTag([]byte(base + "\nbody\n" + m + "\nx\n"))
		if err != nil || tg.Message != "body\n" || !strings.HasPrefix(tg.Signature, m) {
			t.Errorf("%s: %+v %v", m, tg, err)
		}
	}
	// A marker in the middle of a line is not a signature.
	tg, _ := DecodeTag([]byte(base + "\nsee -----BEGIN PGP SIGNATURE-----\n"))
	if tg.Signature != "" {
		t.Error("mid-line marker taken for a signature")
	}
}

func TestHash(t *testing.T) {
	// git hash-object of "hello\n" and of an empty blob, the well-known ids.
	for _, c := range []struct{ data, id string }{
		{"hello\n", "ce013625030ba8dba906f756967f9e9ca394464a"},
		{"", "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"},
	} {
		id, err := ComputeHash(SHA1, Blob, []byte(c.data))
		if err != nil || id.String() != c.id {
			t.Errorf("%q: %v %v", c.data, id, err)
		}
	}
	if h, err := ObjectHeader(Tree, 12); err != nil || string(h) != "tree 12\x00" {
		t.Error("Header", h, err)
	}
	if _, err := NewHasher(0, Blob, 1); !errors.Is(err, ErrAlgo) {
		t.Error(err)
	}
	if _, err := ComputeHash(2, Blob, nil); !errors.Is(err, ErrAlgo) {
		t.Error(err)
	}
	if _, err := NewHasher(SHA1, Blob, -1); err == nil {
		t.Error("negative size accepted")
	}
	h, _ := NewHasher(SHA1, Blob, 5)
	h.Write([]byte("abc"))
	if _, err := h.Sum(); !errors.Is(err, ErrSize) {
		t.Errorf("short: %v", err)
	}
	h.Write([]byte("defg"))
	if _, err := h.Sum(); !errors.Is(err, ErrSize) {
		t.Errorf("long: %v", err)
	}
	if SHA1.String() != "sha1" || Algo(9).String() != "algo(9)" {
		t.Error("Algo.String")
	}
	// The streamed hash equals the one-shot hash.
	h, _ = NewHasher(SHA1, Blob, 6)
	h.Write([]byte("hel"))
	h.Write([]byte("lo\n"))
	if id, err := h.Sum(); err != nil || id.String() != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Errorf("stream: %v %v", id, err)
	}
	// The ids are packfile's.
	var _ packfile.ID = ID{}
}

type collidingHash struct{ hash.Hash }

func (collidingHash) CollisionResistantSum([]byte) ([]byte, bool) { return make([]byte, 20), true }

func TestHashCollision(t *testing.T) {
	old := newSHA1
	newSHA1 = func() hash.Hash { return collidingHash{sha1.New()} }
	defer func() { newSHA1 = old }()
	if id, err := ComputeHash(SHA1, Blob, []byte("x")); !errors.Is(err, packfile.ErrCollision) || id != (ID{}) {
		t.Fatalf("collision: %v %v", id, err)
	}
	if _, err := ComputeHash(SHA1, Blob, []byte("x")); !errors.Is(err, ErrCorrupt) {
		t.Fatal("ErrCollision does not wrap ErrCorrupt")
	}
}

func TestSignatureString(t *testing.T) {
	s := Signature{Name: "A B", Email: "a@b", When: 5, TZ: "-0130"}
	if s.String() != "A B <a@b> 5 -0130" {
		t.Error(s.String())
	}
}
