//go:build unix

package gitproto

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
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
	if err := syscall.Mkfifo(filepath.Join(info, "alternates"), 0o644); err != nil {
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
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
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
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
	if err := syscall.Mkfifo(filepath.Join(bad, "info", "alternates"), 0o644); err != nil {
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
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
	if err := syscall.Mkfifo(filepath.Join(last, "info", "alternates"), 0o644); err != nil {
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
	for _, e := range g.cmd(context.Background(), "version").Env {
		if strings.HasPrefix(e, "GIT_OBJECT_DIRECTORY=") {
			t.Fatalf("no Repo, yet %s", e)
		}
	}
	r := openRepo(t, layout(t, nil).Dir)
	r.ObjectsDir = "/somewhere/objects"
	g = &GitRepo{Dir: r.GitDir, Repo: r}
	found := false
	for _, e := range g.cmd(context.Background(), "version").Env {
		found = found || e == "GIT_OBJECT_DIRECTORY=/somewhere/objects"
	}
	if !found || g.objectsDir() != "/somewhere/objects" {
		t.Fatal("GIT_OBJECT_DIRECTORY not passed")
	}
}

// A directory full of FIFOs spends the budget: skipped entries are charged.
func TestLooseWalkChargesNonRegularEntries(t *testing.T) {
	old := maxRefCount
	defer func() { maxRefCount = old }()
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	for i := range 5 {
		if err := syscall.Mkfifo(filepath.Join(g.Dir, "refs", "heads", "f"+strconv.Itoa(i)), 0o644); err != nil {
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
	top := filepath.Join(g.Dir, "objects")
	deep := filepath.Join(root, "x", "y")    // link -> y, so link/.. is x
	trap := filepath.Join(root, "x", "trap") // x/trap holds the FIFO
	for _, d := range []string{top, deep, trap, filepath.Join(top, "trap")} {
		if err := os.MkdirAll(filepath.Join(d, "info"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(trap, "info", "alternates"), 0o644); err != nil {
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
	top := filepath.Join(g.Dir, "objects")
	bad := filepath.Join(root, "bad")
	for _, d := range []string{top, filepath.Join(bad, "info")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(bad, "info", "alternates"), 0o644); err != nil {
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
	top := filepath.Join(g.Dir, "objects")
	plain := filepath.Join(root, "plainfile")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "bad")
	if err := os.MkdirAll(filepath.Join(bad, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(bad, "info", "alternates"), 0o644); err != nil {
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
		got, end, ok := unquoteC(c.in)
		if got != c.want || end != c.end || ok != c.ok {
			t.Errorf("unquoteC(%q) = %q,%d,%v; want %q,%d,%v", c.in, got, end, ok, c.want, c.end, c.ok)
		}
	}
}

func TestRealPathGetwdFailure(t *testing.T) {
	old := getwdFn
	defer func() { getwdFn = old }()
	getwdFn = func() (string, error) { return "", errors.New("no cwd") }
	if p, err := realPath("."); err == nil { // "/." would resolve, so only the error refuses
		t.Fatalf("realPath(.) = %q, nil; want the getwd error", p)
	}
	if _, err := realPath("/"); err != nil {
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
		got := parseAlternates(c.in, base)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// Without a Repo, a linked worktree's git directory names the shared directory
// in "commondir"; its objects are the ones git uses.
func TestObjectsDirFollowsCommondir(t *testing.T) {
	root := t.TempDir()
	common := filepath.Join(root, "common")
	wt := filepath.Join(common, "worktrees", "w")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	g := &GitRepo{Dir: wt}
	if got, want := g.objectsDir(), filepath.Join(wt, "objects"); got != want {
		t.Fatalf("no commondir: %s, want %s", got, want)
	}
	if err := os.WriteFile(filepath.Join(wt, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := g.objectsDir(), filepath.Join(common, "objects"); got != want {
		t.Fatalf("relative commondir: %s, want %s", got, want)
	}
	if err := os.WriteFile(filepath.Join(wt, "commondir"), []byte(common+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := g.objectsDir(), filepath.Join(common, "objects"); got != want {
		t.Fatalf("absolute commondir: %s, want %s", got, want)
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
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
	g := &GitRepo{Dir: filepath.Join(root, "main")}
	writeAlt(t, filepath.Join(g.Dir, "objects"), "")
	readAlternatesFn = func(io.Reader) ([]byte, error) { return nil, syscall.EIO }
	t.Cleanup(func() { readAlternatesFn = readAlternates })
	if err := g.checkAlternates(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("got %v, want the read error", err)
	}
}
