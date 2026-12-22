//go:build unix

package gitproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/go-vcs/gitproto/internal/alternates"
	"golang.org/x/sys/unix"
	"testing"
	"time"

	grepo "github.com/go-vcs/gitproto/repo"
)

// A permission error on a loose ref keeps its errno: it is reported as unreadable,
// never as "not a regular file".
func TestRefPermissionErrorKeepsItsErrno(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 file")
	}
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	p := filepath.Join(g.Dir, "refs", "heads", "main")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p, 0o644)
	_, err := native(t, NewGitRepo(openRepo(t, g.Dir)))
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("want fs.ErrPermission, got %v", err)
	}
	if strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a permission error called non-regular: %v", err)
	}
}

// Many small directories whose total exceeds the budget are refused, though each
// directory is far under the per-directory bound.
func TestLooseWalkTotalEntryBudget(t *testing.T) {
	old := maxRefCount
	defer func() { maxRefCount = old }()
	files := map[string]string{"refs/heads/main": oidA + "\n"}
	g := layout(t, files)
	for i := range 6 {
		if err := os.MkdirAll(filepath.Join(g.Dir, "refs", "tags", string(rune('a'+i))), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// refs/heads, refs/tags and six empty directories: 8 directories.
	maxRefCount = 7
	var eb *errRefBound
	if _, err := native(t, NewGitRepo(openRepo(t, g.Dir))); !errors.As(err, &eb) {
		t.Fatalf("over the total budget: %v", err)
	}
	maxRefCount = 8
	if _, err := native(t, NewGitRepo(openRepo(t, g.Dir))); err != nil {
		t.Fatalf("at the total budget: %v", err)
	}
}

// A FIFO at objects/info/alternates is refused before pack-objects starts.
func TestWritePackRefusesNonRegularAlternates(t *testing.T) {
	g := layout(t, nil)
	info := filepath.Join(g.Dir, "objects", "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(info, "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- NewGitRepo(openRepo(t, g.Dir)).WritePack(context.Background(), PackRequest{Wants: []string{oidA}}, io.Discard)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("WritePack hangs on a FIFO alternates")
	}
}

// gitDirAt is a Repo-less GitRepo on dir with the shape git requires of a git
// directory (HEAD, objects/, refs/).
func gitDirAt(t *testing.T, dir string) *GitRepo {
	t.Helper()
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &GitRepo{Dir: dir}
}

// writeAlt makes dir/info/alternates with the given content.
func writeAlt(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "info", "alternates"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckAlternatesChain(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	top := filepath.Join(g.Dir, "objects")
	mid := filepath.Join(root, "mid")
	bad := filepath.Join(root, "bad")
	for _, d := range []string{top, mid, bad} {
		if err := os.MkdirAll(filepath.Join(d, "info"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.checkAlternates(); err != nil {
		t.Fatalf("no alternates: %v", err)
	}

	// A symlink to a regular file is legitimate.
	real := filepath.Join(root, "real-alternates")
	if err := os.WriteFile(real, []byte("# comment\n\n"+mid+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(top, "info", "alternates")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := g.checkAlternates(); err != nil {
		t.Fatalf("symlink to a regular file: %v", err)
	}

	// A symlink to a FIFO is not.
	fifo := filepath.Join(root, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(link)
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatal(err)
	}
	if err := g.checkAlternates(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlink to a FIFO: %v", err)
	}
	os.Remove(link)

	// Top level regular, relative entry (resolved against the holding objects
	// dir), whose own info/alternates is a FIFO: refused.
	writeAlt(t, top, "../../bad\n")
	if err := unix.Mkfifo(filepath.Join(bad, "info", "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.checkAlternates(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("FIFO two levels down: %v", err)
	}

	// Quoted entry.
	writeAlt(t, top, strconv.Quote(bad)+"\n")
	if err := g.checkAlternates(); err == nil {
		t.Fatal("quoted entry not followed")
	}

	// An oversized file is refused.
	writeAlt(t, top, strings.Repeat("#", maxAlternatesBytes+1))
	if err := g.checkAlternates(); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("oversized: %v", err)
	}

	// A cycle ends; so does a missing entry.
	writeAlt(t, top, top+"\n"+filepath.Join(root, "absent")+"\n")
	if err := g.checkAlternates(); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	// More directories than the bound are refused.
	var sb strings.Builder
	for i := range maxAlternatesDirs + 1 {
		d := "d" + strconv.Itoa(i)
		if err := os.Mkdir(filepath.Join(top, d), 0o755); err != nil {
			t.Fatal(err)
		}
		sb.WriteString(d + "\n")
	}
	writeAlt(t, top, sb.String())
	if err := g.checkAlternates(); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("fan-out: %v", err)
	}
}

// Beyond git's nesting depth the chain is ignored by git, so a FIFO there is not
// followed; within it, it is refused.
func TestCheckAlternatesDepth(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	dirs := []string{filepath.Join(g.Dir, "objects")}
	for i := 1; i <= maxAlternatesDepth+3; i++ {
		dirs = append(dirs, filepath.Join(root, "l"+strconv.Itoa(i)))
	}
	for i, d := range dirs[:len(dirs)-1] {
		writeAlt(t, d, dirs[i+1]+"\n")
	}
	last := dirs[len(dirs)-1]
	if err := os.MkdirAll(filepath.Join(last, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(last, "info", "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.checkAlternates(); err != nil {
		t.Fatalf("too deep, git ignores it: %v", err)
	}
	// Shorten the chain so the FIFO sits at the last followed level.
	writeAlt(t, dirs[maxAlternatesDepth], last+"\n")
	if err := g.checkAlternates(); err == nil {
		t.Fatal("FIFO inside the depth not refused")
	}
}

// git is given the object directory the check walked.
func TestCmdPassesObjectsDir(t *testing.T) {
	g := &GitRepo{Dir: t.TempDir()}
	c0, err := g.cmd(context.Background(), "version")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c0.Env {
		if strings.HasPrefix(e, "GIT_OBJECT_DIRECTORY=") {
			t.Fatalf("no Repo, yet %s", e)
		}
	}
	r := openRepo(t, layout(t, nil).Dir)
	r.ObjectsDir = "/somewhere/objects"
	g = &GitRepo{Dir: r.GitDir, Repo: r}
	found := false
	c1, err := g.cmd(context.Background(), "version")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c1.Env {
		found = found || e == "GIT_OBJECT_DIRECTORY=/somewhere/objects"
	}
	if od, err := g.objectsDir(); !found || err != nil || od != "/somewhere/objects" {
		t.Fatal("GIT_OBJECT_DIRECTORY not passed")
	}
}

// A directory full of FIFOs spends the budget: skipped entries are charged.
func TestLooseWalkChargesNonRegularEntries(t *testing.T) {
	old := maxRefCount
	defer func() { maxRefCount = old }()
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	for i := range 5 {
		if err := unix.Mkfifo(filepath.Join(g.Dir, "refs", "heads", "f"+strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	maxRefCount = 5 // refs/heads is a sixth non-regular charge with the five FIFOs
	var eb *errRefBound
	if _, err := native(t, NewGitRepo(openRepo(t, g.Dir))); !errors.As(err, &eb) {
		t.Fatalf("FIFOs over the budget: %v", err)
	}
	maxRefCount = 6
	if _, err := native(t, NewGitRepo(openRepo(t, g.Dir))); err != nil {
		t.Fatalf("FIFOs at the budget: %v", err)
	}
}

func TestCheckAlternatesUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	top := filepath.Join(g.Dir, "objects")
	writeAlt(t, top, "")
	p := filepath.Join(top, "info", "alternates")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(p, 0o644) })
	// git warns and goes on without an alternates file it cannot open.
	if err := g.checkAlternates(); err != nil {
		t.Fatalf("unreadable file: %v", err)
	}
}

// git realpaths the base and the joined path, so "link/.." names the link
// target's parent, not the text-cleaned path: the guard must open what git opens.
func TestCheckAlternatesResolvesSymlinksBeforeDotDot(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	top := filepath.Join(g.Dir, "objects")
	deep := filepath.Join(root, "x", "y")    // link -> y, so link/.. is x
	trap := filepath.Join(root, "x", "trap") // x/trap holds the FIFO
	for _, d := range []string{top, deep, trap, filepath.Join(top, "trap")} {
		if err := os.MkdirAll(filepath.Join(d, "info"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(trap, "info", "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deep, filepath.Join(top, "link")); err != nil {
		t.Fatal(err)
	}
	// Text-cleaned, link/../trap is top/trap (harmless); git opens x/trap (FIFO).
	writeAlt(t, top, "link/../trap\n")
	if err := g.checkAlternates(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlink/.. entry: %v", err)
	}
}

func TestCheckAlternatesQuotedNULEndsEntry(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	top := filepath.Join(g.Dir, "objects")
	bad := filepath.Join(root, "bad")
	for _, d := range []string{top, filepath.Join(bad, "info")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(bad, "info", "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	// git sees the C string "<bad>", whatever follows the escaped NUL.
	writeAlt(t, top, `"`+bad+`\000tail"`+"\n")
	if err := g.checkAlternates(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("quoted \\000 entry: %v", err)
	}
}

func TestCheckAlternatesSkipsUnusableEntries(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	top := filepath.Join(g.Dir, "objects")
	plain := filepath.Join(root, "plainfile")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "bad")
	if err := os.MkdirAll(filepath.Join(bad, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(bad, "info", "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A regular file as an entry is skipped; the next entry is still read.
	writeAlt(t, top, plain+"\n")
	if err := g.checkAlternates(); err != nil {
		t.Fatalf("file entry: %v", err)
	}
	writeAlt(t, top, plain+"\n"+bad+"\n")
	if err := g.checkAlternates(); err == nil {
		t.Fatal("entry after a skipped one not read")
	}
}

// Table from git's unquote_c_style and parse_alternates (quote.c,
// odb/source-files.c): the raw entries before realpath.
func TestUnquoteC(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		end  int
		ok   bool
	}{
		{`"abc"`, "abc", 5, true},
		{`"a\tb\\c\"d"`, "a\tb\\c\"d", 12, true},
		{`"\101"`, "A", 6, true},        // octal, first digit 0-3
		{`"\477"`, "", 0, false},        // first octal digit over 3
		{`"\18"`, "", 0, false},         // digit over 7
		{`"\x41"`, "", 0, false},        // Go accepts, git rejects
		{`"\u` + `0041"`, "", 0, false}, // Go accepts, git rejects
		{`"\'"`, "", 0, false},          // Go accepts, git rejects
		{`"abc`, "", 0, false},          // no closing quote
		{`"abc\`, "", 0, false},         // backslash at the end
		{`"abc"def`, "abc", 5, true},    // trailing text is left for the caller
		{`abc`, "", 0, false},
		{`a"b"`, "", 0, false}, // must start with a quote
		{``, "", 0, false},
		{`"\17`, "", 0, false},   // octal cut short
		{`"\1/7"`, "", 0, false}, // second digit below 0
		{`"\189"`, "", 0, false}, // second digit over 7
		{`"\17/"`, "", 0, false}, // third digit below 0
		{`"\178"`, "", 0, false}, // third digit over 7
		{`"\377"`, "\xff", 6, true},
	} {
		got, end, ok := alternates.UnquoteC(c.in)
		if got != c.want || end != c.end || ok != c.ok {
			t.Errorf("unquoteC(%q) = %q,%d,%v; want %q,%d,%v", c.in, got, end, ok, c.want, c.end, c.ok)
		}
	}
}

func TestRealPathGetwdFailure(t *testing.T) {
	old := alternates.GetwdFn
	defer func() { alternates.GetwdFn = old }()
	alternates.GetwdFn = func() (string, error) { return "", errors.New("no cwd") }
	if p, err := alternates.RealPath("."); err == nil { // "/." would resolve, so only the error refuses
		t.Fatalf("realPath(.) = %q, nil; want the getwd error", p)
	}
	if _, err := alternates.RealPath("/"); err != nil {
		t.Fatalf("absolute path must not need the cwd: %v", err)
	}
}

func TestParseAlternatesLikeGit(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a", "b", "c", "x/y"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := func(d string) string { return filepath.Join(root, d) }
	for _, c := range []struct {
		name, in string
		want     []string
	}{
		{"comment and blank", "# c\n\n" + p("a") + "\n", []string{p("a")}},
		{"quoted with escape", `"` + p("a") + `"` + "\n", []string{p("a")}},
		// Broken quoting falls back to the raw line, which does not resolve.
		{"broken quote is raw", `"` + p("a") + "\n" + p("b") + "\n", []string{p("b")}},
		// One character after the closing quote is skipped, the rest read on.
		{"text after quote", `"` + p("a") + `"Xb` + "\n", []string{p("a")}}, // "b" is x/y/b: absent
		{"text after quote, entry", `"` + p("a") + `"X` + p("b") + "\n", []string{p("a"), p("b")}},
		{"hex escape rejected", `"` + p("a") + `\x41"` + "\n" + p("c") + "\n", []string{p("c")}},
		{"relative", "../../c\n", []string{p("c")}}, // against base p("x/y")
		{"NUL ends the string", p("a") + "\n\x00" + p("b") + "\n", []string{p("a")}},
		{"missing entry skipped", p("nope") + "\n" + p("b") + "\n", []string{p("b")}},
	} {
		base := p("x/y")
		got := alternates.Parse(c.in, base)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// Without a Repo, a linked worktree's git directory names the shared directory
// in "commondir"; its objects are the ones git uses.
func TestObjectsDirFollowsCommondir(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir()) // git realpaths commondir
	if err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(root, "common")
	wt := filepath.Join(common, "worktrees", "w")
	for _, d := range []string{wt, filepath.Join(wt, "objects"), filepath.Join(wt, "refs"), filepath.Join(common, "objects"), filepath.Join(common, "refs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "HEAD"), []byte("ref: refs/heads/w\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &GitRepo{Dir: wt}
	mustDir := func(label, want string) {
		t.Helper()
		got, err := g.objectsDir()
		if err != nil || got != want {
			t.Fatalf("%s: %q, %v; want %s", label, got, err, want)
		}
	}
	mustDir("no commondir", filepath.Join(wt, "objects"))
	if err := os.WriteFile(filepath.Join(wt, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustDir("relative commondir", filepath.Join(common, "objects"))
	if err := os.WriteFile(filepath.Join(wt, "commondir"), []byte(common+"\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustDir("absolute commondir", filepath.Join(common, "objects"))
}

// A commondir reached through a symlink is resolved the way git's realpath does,
// so "link/.." names the parent of the link's target, not the textual parent.
// commondir is read up to 4096 bytes (setup.c strbuf_read hint, git's limit):
// exactly 4096 is accepted, one more is refused.
func TestReadCommonDirSizeBoundary(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	gd := filepath.Join(root, "g")
	if err := os.MkdirAll(gd, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		n  int
		ok bool
	}{{4096, true}, {4097, false}} {
		body := "../c" + strings.Repeat("\n", tc.n-len("../c"))
		if err := os.WriteFile(filepath.Join(gd, "commondir"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := readCommonDir(gd)
		if tc.ok && (err != nil || got != filepath.Join(root, "c")) {
			t.Errorf("%d bytes: %q, %v", tc.n, got, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%d bytes accepted", tc.n)
		}
	}
}

// validate_headref's object-name forms hold at their edges: exactly 40 or 64
// hex digits with nothing after them, and every digit class up to its limits.
func TestValidateHeadRefHexEdges(t *testing.T) {
	d := t.TempDir()
	try := func(content string) error {
		p := filepath.Join(d, "HEAD")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return validateHeadRef(p)
	}
	for _, ok := range []string{"09afAF" + strings.Repeat("0", 34), strings.Repeat("9", 40), strings.Repeat("f", 64), strings.Repeat("A", 40)} {
		if err := try(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, c := range []string{"/", ":", "`", "g", "@", "G"} {
		if err := try(c + strings.Repeat("0", 39)); err == nil {
			t.Errorf("%q first accepted", c)
		}
		if err := try(strings.Repeat("0", 39) + c); err == nil {
			t.Errorf("%q last accepted", c)
		}
	}
}

func TestObjectsDirRealpathsCommondir(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "deep", "real")
	common := filepath.Join(root, "deep", "common")
	wt := filepath.Join(root, "wt")
	for _, d := range []string{real, filepath.Join(common, "objects"), filepath.Join(common, "refs"), wt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "HEAD"), []byte("ref: refs/heads/w\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Textually ../link/../common is root/common (absent); through the link it is deep/common.
	if err := os.WriteFile(filepath.Join(wt, "commondir"), []byte("../link/../common\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := (&GitRepo{Dir: wt}).objectsDir()
	if want := filepath.Join(common, "objects"); err != nil || got != want {
		t.Fatalf("%q, %v; want %s", got, err, want)
	}
}

// With a Repo that sets no ObjectsDir, Dir/objects is used as it always was: Dir
// is not required to look like a git directory.
func TestObjectsDirWithRepoNeedsNoGitDirectory(t *testing.T) {
	d := t.TempDir()
	got, err := (&GitRepo{Dir: d, Repo: &grepo.Repository{}}).objectsDir()
	if err != nil || got != filepath.Join(d, "objects") {
		t.Fatalf("%q, %v", got, err)
	}
}

// What git would die on or block on is refused, not ignored: an empty or
// unreadable commondir, one that is not a regular file (a FIFO), one naming a
// directory that does not exist; and a Dir that is not a git directory at all.
func TestObjectsDirRefusesWhatGitRefuses(t *testing.T) {
	mk := func(t *testing.T) string {
		t.Helper()
		d := t.TempDir()
		for _, s := range []string{"objects", "refs"} {
			if err := os.MkdirAll(filepath.Join(d, s), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(d, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cd := func(d string) string { return filepath.Join(d, "commondir") }
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, d string)
		want  string
	}{
		{"empty commondir", func(t *testing.T, d string) { _ = os.WriteFile(cd(d), nil, 0o644) }, "failed to read"},
		{"dangling commondir symlink", func(t *testing.T, d string) {
			if err := os.Symlink(filepath.Join(d, "nowhere"), cd(d)); err != nil {
				t.Fatal(err)
			}
		}, "failed to read"},
		{"FIFO commondir", func(t *testing.T, d string) {
			if err := unix.Mkfifo(cd(d), 0o644); err != nil {
				t.Fatal(err)
			}
		}, " is not a regular file"},
		{"directory commondir", func(t *testing.T, d string) { _ = os.Mkdir(cd(d), 0o755) }, " is not a regular file"},
		{"huge commondir", func(t *testing.T, d string) { _ = os.WriteFile(cd(d), []byte(strings.Repeat("a", 5000)), 0o644) }, "larger than"},
		{"commondir to nowhere", func(t *testing.T, d string) { _ = os.WriteFile(cd(d), []byte("nowhere\n"), 0o644) }, "names"},
		{"commondir without objects", func(t *testing.T, d string) {
			o := t.TempDir()
			_ = os.WriteFile(cd(d), []byte(o+"\n"), 0o644)
		}, "no objects/"},
		{"no HEAD", func(t *testing.T, d string) { _ = os.Remove(filepath.Join(d, "HEAD")) }, "not a git directory"},
		{"HEAD of nonsense", func(t *testing.T, d string) {
			_ = os.WriteFile(filepath.Join(d, "HEAD"), []byte("hello\n"), 0o644)
		}, "neither a ref"},
		{"HEAD a FIFO", func(t *testing.T, d string) {
			_ = os.Remove(filepath.Join(d, "HEAD"))
			if err := unix.Mkfifo(filepath.Join(d, "HEAD"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		{"no refs", func(t *testing.T, d string) { _ = os.Remove(filepath.Join(d, "refs")) }, "no refs/"},
		{"no objects", func(t *testing.T, d string) { _ = os.Remove(filepath.Join(d, "objects")) }, "no objects/"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := mk(t)
			c.setup(t, d)
			done := make(chan error, 1)
			go func() { _, err := (&GitRepo{Dir: d}).objectsDir(); done <- err }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("want an error containing %q, got %v", c.want, err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("objectsDir blocked")
			}
		})
	}
}

// HEAD forms git accepts (validate_headref): a symlink to refs/..., "ref:" with
// any spaces, and a detached hex object name of either width.
func TestValidateHeadRefAcceptsGitsForms(t *testing.T) {
	d := t.TempDir()
	hex40 := strings.Repeat("ab", 20)
	hex64 := strings.Repeat("cd", 32)
	for name, content := range map[string]string{"a": "ref: refs/heads/x\n", "b": "ref:refs/heads/x", "c": "ref:   \trefs/heads/x", "d": hex40 + "\n", "e": hex64, "f": hex40 + " trailing"} {
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := validateHeadRef(p); err != nil {
			t.Errorf("%q refused: %v", content, err)
		}
	}
	if err := os.Symlink("refs/heads/x", filepath.Join(d, "sym")); err != nil {
		t.Fatal(err)
	}
	if err := validateHeadRef(filepath.Join(d, "sym")); err != nil {
		t.Errorf("symlink to refs/: %v", err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(d, "bad")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"bad", "missing"} {
		if err := validateHeadRef(filepath.Join(d, p)); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
	for name, content := range map[string]string{"g": "ref: heads/x", "h": strings.Repeat("a", 39), "i": "refs/heads/x", "j": strings.Repeat("g", 40)} {
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := validateHeadRef(p); err == nil {
			t.Errorf("%q accepted", content)
		}
	}
}

// WritePack, which runs the check first, refuses a Repo-less Dir that is not a
// git directory instead of handing it to git.
func TestWritePackRefusesAPlainDirectory(t *testing.T) {
	g := &GitRepo{Dir: t.TempDir(), GitTimeout: 20 * time.Second}
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("crashed instead of refusing: %v", r)
			}
		}()
		err = g.WritePack(context.Background(), PackRequest{Wants: []string{oidA}}, io.Discard)
	}()
	if err == nil || !strings.Contains(err.Error(), "not a git directory") {
		t.Fatalf("got %v", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestReadAlternatesBounds(t *testing.T) {
	if _, err := readAlternates(failingReader{}); err == nil {
		t.Fatal("read error swallowed")
	}
	if _, err := readAlternates(strings.NewReader(strings.Repeat("x", maxAlternatesBytes+1))); err == nil {
		t.Fatal("oversize accepted")
	}
	b, err := readAlternates(strings.NewReader(strings.Repeat("x", maxAlternatesBytes)))
	if err != nil || len(b) != maxAlternatesBytes {
		t.Fatalf("at the bound: %d bytes, %v", len(b), err)
	}
}

func TestCheckAlternatesExaminesEachDirOnce(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	top := filepath.Join(g.Dir, "objects")
	a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	// Diamond top -> a,b ; a -> c ; b -> c ; c listed twice by b.
	writeAlt(t, top, a+"\n"+b+"\n"+a+"\n")
	writeAlt(t, a, c+"\n")
	writeAlt(t, b, c+"\n"+c+"\n")
	writeAlt(t, c, "")
	count := map[string]int{}
	alternatesExamineHook = func(d string) { count[d]++ }
	t.Cleanup(func() { alternatesExamineHook = nil })
	if err := g.checkAlternates(); err != nil {
		t.Fatal(err)
	}
	if len(count) != 4 {
		t.Fatalf("examined %v, want 4 dirs", count)
	}
	for d, n := range count {
		if n != 1 {
			t.Errorf("%s examined %d times", d, n)
		}
	}
}

func TestCheckAlternatesReadFailureRefuses(t *testing.T) {
	root := t.TempDir()
	g := gitDirAt(t, filepath.Join(root, "main"))
	writeAlt(t, filepath.Join(g.Dir, "objects"), "")
	readAlternatesFn = func(io.Reader) ([]byte, error) { return nil, syscall.EIO }
	t.Cleanup(func() { readAlternatesFn = readAlternates })
	if err := g.checkAlternates(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("got %v, want the read error", err)
	}
}
