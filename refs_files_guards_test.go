package gitproto

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/repo"
)

// layout writes a git directory (config "[core]", HEAD on refs/heads/main)
// with the given files, relative to it, and returns a repo whose git is dead.
func layout(t *testing.T, files map[string]string) *GitRepo {
	t.Helper()
	dir := t.TempDir()
	all := map[string]string{"config": "[core]\n", "HEAD": "ref: refs/heads/main\n"}
	for k, v := range files {
		all[k] = v
	}
	for _, d := range []string{filepath.Join("refs", "heads"), "objects"} { // objects: Open needs it
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range all {
		p := filepath.Join(dir, k)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &GitRepo{Dir: dir, Git: filepath.Join(dir, "no-such-git")}
}

// native runs refsNative with a deadline, so that a loop that stops
// terminating fails the test instead of hanging it.
func native(t *testing.T, g *GitRepo) ([]Ref, error) {
	t.Helper()
	type res struct {
		refs []Ref
		err  error
	}
	c := make(chan res, 1)
	go func() {
		r, err := g.refsNative(context.Background(), true)
		c <- res{r, err}
	}()
	select {
	case r := <-c:
		return r.refs, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("refsNative did not terminate")
		return nil, nil
	}
}

func TestNativeRefsRefusals(t *testing.T) {
	hdr := "# pack-refs with: peeled fully-peeled sorted \n"
	cases := map[string]map[string]string{
		"no HEAD":                 {"HEAD": ""},
		"garbage loose ref":       {"refs/heads/main": "hello\n"},
		"loose ref to HEAD":       {"refs/heads/main": "ref: HEAD\n"},
		"loose ref to bad name":   {"refs/heads/main": "ref: refs/a..b\n"},
		"loose bad name":          {"refs/heads/x~y": oidA + "\n"},
		"HEAD to non-refs":        {"HEAD": "ref: HEAD\n"},
		"packed bad header":       {"packed-refs": "# something else\n"},
		"packed fully-peeled hdr": {"packed-refs": "# fully-peeled\n" + oidA + " refs/heads/main\n"},
		"dangling symref":         {"refs/heads/a": "ref: refs/heads/nope\n"},
		"symref cycle":            {"refs/heads/a": "ref: refs/heads/b\n", "refs/heads/b": "ref: refs/heads/a\n"},
		"self symref":             {"refs/heads/a": "ref: refs/heads/a\n"},
		"config section unclosed": {"config": "[extensions\n\trefStorage = files\n"},
		"config lookalike key":    {"config": "[extensions]\n\trefStorageFoo = files\n"},
		"config bare key":         {"config": "[extensions]\n\trefStorage\n"},
	}
	_ = hdr
	for name, files := range cases {
		_, err := native(t, layout(t, files))
		if !errors.Is(err, errUnsupported) {
			t.Errorf("%s: got %v, want errUnsupported", name, err)
		}
	}
	// No HEAD at all.
	nh := layout(t, nil)
	if err := os.Remove(filepath.Join(nh.Dir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := native(t, nh); !errors.Is(err, errUnsupported) {
		t.Errorf("missing HEAD: %v", err)
	}
	// No refs/ at all.
	g := layout(t, nil)
	if err := os.RemoveAll(filepath.Join(g.Dir, "refs")); err != nil {
		t.Fatal(err)
	}
	if _, err := native(t, g); !errors.Is(err, errUnsupported) {
		t.Errorf("no refs/: %v", err)
	}
	// A loose ref that is a symlink.
	if runtime.GOOS != "windows" {
		g := layout(t, nil)
		if err := os.Symlink("main", filepath.Join(g.Dir, "refs", "heads", "l")); err != nil {
			t.Fatal(err)
		}
		if _, err := native(t, g); !errors.Is(err, errUnsupported) {
			t.Errorf("symlink: %v", err)
		}
	}
}

// A chain of five links resolves, six do not: the bound is git's, and it is
// asserted on both sides.
func TestSymrefChainBound(t *testing.T) {
	chain := func(n int) *GitRepo {
		files := map[string]string{"refs/heads/end": oidA + "\n"}
		for i := 0; i < n; i++ {
			next := "refs/heads/s" + string(rune('0'+i+1))
			if i == n-1 {
				next = "refs/heads/end"
			}
			files["refs/heads/s"+string(rune('0'+i))] = "ref: " + next + "\n"
		}
		return layout(t, files)
	}
	got, err := native(t, chain(maxSymrefDepth))
	if err != nil {
		t.Fatalf("chain of %d: %v", maxSymrefDepth, err)
	}
	var s0 Ref
	for _, r := range got {
		if r.Name == "refs/heads/s0" {
			s0 = r
		}
	}
	if s0.ID != oidA || s0.Target != "refs/heads/end" {
		t.Fatalf("s0 = %+v", s0)
	}
	if _, err := native(t, chain(maxSymrefDepth+1)); !errors.Is(err, errUnsupported) {
		t.Fatalf("chain of %d: %v", maxSymrefDepth+1, err)
	}
}

func TestNativeRefsCountBounds(t *testing.T) {
	old := maxRefCount
	defer func() { maxRefCount = old }()
	hdr := "# pack-refs with: peeled fully-peeled sorted \n"
	var eb *errRefBound

	// Loose walk: two refs, bound of one.
	two := map[string]string{"refs/heads/a": oidA + "\n", "refs/heads/b": oidA + "\n"}
	maxRefCount = 1
	if _, err := native(t, layout(t, two)); !errors.As(err, &eb) {
		t.Errorf("loose count: %v", err)
	}
	maxRefCount = 2
	if _, err := native(t, layout(t, two)); err != nil {
		t.Errorf("loose count at the bound: %v", err)
	}

	// Merge: one loose, two packed, bound of two.
	mixed := map[string]string{
		"refs/heads/a": oidA + "\n",
		"packed-refs":  hdr + oidA + " refs/heads/p\n" + oidA + " refs/heads/q\n",
	}
	maxRefCount = 2
	if _, err := native(t, layout(t, mixed)); !errors.As(err, &eb) {
		t.Errorf("merge count: %v", err)
	}
	maxRefCount = 3
	if _, err := native(t, layout(t, mixed)); err != nil {
		t.Errorf("merge count at the bound: %v", err)
	}

	// Loose walk across directories: no directory lists more than two
	// entries and the walk charges two directories (refs/heads, refs/heads/x),
	// so neither ReadDir's limit nor the walk budget refuses; only the count
	// of loose refs does. All under refs/heads/, so no ref needs git to peel.
	spread := map[string]string{
		"refs/heads/a":   oidA + "\n",
		"refs/heads/x/b": oidA + "\n",
		"refs/heads/x/c": oidA + "\n",
	}
	maxRefCount = 2
	if _, err := native(t, layout(t, spread)); !errors.As(err, &eb) {
		t.Errorf("loose count across directories: %v", err)
	}
	maxRefCount = 3
	if _, err := native(t, layout(t, spread)); err != nil {
		t.Errorf("loose count across directories at the bound: %v", err)
	}
}

func TestParseRefContentRefusesTargetsOutsideRefs(t *testing.T) {
	for _, in := range []string{
		"ref: HEAD\n",
		"ref: heads/main\n",
		"ref: refs/heads/a..b\n",
		"ref: refs/heads/a.lock\n",
		"ref: \n",
	} {
		if target, id, err := parseRefContent([]byte(in)); !errors.Is(err, errUnsupported) {
			t.Errorf("parseRefContent(%q) = %q, %q, %v; want errUnsupported", in, target, id, err)
		}
	}
	if target, _, err := parseRefContent([]byte("ref: refs/heads/main\n")); err != nil || target != "refs/heads/main" {
		t.Errorf("valid symref: %q, %v", target, err)
	}
}

func TestHeadBound(t *testing.T) {
	g := layout(t, map[string]string{"HEAD": "ref: refs/heads/" + strings.Repeat("x", maxRefLineBytes) + "\n"})
	var eb *errRefBound
	if _, err := native(t, g); !errors.As(err, &eb) {
		t.Fatalf("oversized HEAD: %v", err)
	}
}

func TestWalkLooseVanishedDir(t *testing.T) {
	g := layout(t, map[string]string{"refs/file": ""})
	r := openRepo(t, g.Dir)
	all := map[string]*rawRef{}
	// Below refs/ a directory packed away during the walk is not an error ...
	if err := walkLoose(context.Background(), r, "refs/x", 1, all); err != nil {
		t.Fatalf("depth 1: %v", err)
	}
	// A path that is not a directory is not a vanished one.
	// (Windows reports a file read as a directory as "path not found".)
	if err := walkLoose(context.Background(), r, "refs/file", 1, all); runtime.GOOS != "windows" && !errors.Is(err, errUnsupported) {
		t.Fatalf("not a dir: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("%v", all)
	}
	// ... but refs/ itself missing is not a repository we read.
	if err := os.RemoveAll(filepath.Join(g.Dir, "refs")); err != nil {
		t.Fatal(err)
	}
	if err := walkLoose(context.Background(), r, "refs", 0, all); !errors.Is(err, errUnsupported) {
		t.Fatalf("depth 0: %v", err)
	}
}

// openRepo opens dir as a repository for the test and closes it with it.
func openRepo(t *testing.T, dir string) *repo.Repository {
	t.Helper()
	r, err := repo.Open(dir, repo.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// A ref larger than the bound is refused (errRefBound), not read and not handed
// to git; so is a packed-refs file and a config.
func TestHostileOversizedRef(t *testing.T) {
	var eb *errRefBound
	big := strings.Repeat("a", maxRefLineBytes+1)
	if _, err := native(t, layout(t, map[string]string{"refs/heads/big": big})); !errors.As(err, &eb) {
		t.Errorf("loose ref: %v", err)
	}
	old := maxPackedRefsBytes
	defer func() { maxPackedRefsBytes = old }()
	maxPackedRefsBytes = 16
	if _, err := native(t, layout(t, map[string]string{"packed-refs": strings.Repeat("#", 17)})); !errors.As(err, &eb) {
		t.Errorf("packed-refs: %v", err)
	}
}

// A repository opened by the caller is read through its handles, and a bare
// repository needs no work tree.
func TestRefsThroughAnOpenedRepository(t *testing.T) {
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	r := openRepo(t, g.Dir)
	ng := NewGitRepo(r)
	ng.Git = g.Git
	if ng.Dir != r.GitDir {
		t.Fatalf("Dir %q, GitDir %q", ng.Dir, r.GitDir)
	}
	got, err := native(t, ng)
	if err != nil || len(got) != 2 || got[0].Name != "HEAD" || got[1].ID != oidA {
		t.Fatalf("%+v %v", got, err)
	}
	// A directory that does not open is git's to judge.
	if _, err := (&GitRepo{Dir: filepath.Join(t.TempDir(), "none")}).refsNative(context.Background(), true); !errors.Is(err, errUnsupported) {
		t.Fatalf("unopenable: %v", err)
	}
	if _, err := (&GitRepo{}).refsNative(context.Background(), true); !errors.Is(err, errUnsupported) {
		t.Fatalf("no Dir: %v", err)
	}
}

// fakeGit writes an executable that answers cat-file --batch-check with
// body and exits with code.
func fakeGit(t *testing.T, body string, code string) string {
	t.Helper()
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	p := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("go", "build", "-o", p, "./testdata/fakegit").CombinedOutput(); err != nil {
		t.Fatalf("build fakegit: %v\n%s", err, out)
	}
	// body spells newlines as \n; the stand-in answers by key (cat-file).
	answers := map[string]string{"cat-file.out": strings.ReplaceAll(body, `\n`, "\n"), "cat-file.rc": code}
	for k, v := range answers {
		if err := os.WriteFile(filepath.Join(filepath.Dir(p), k), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestPeelAnswers(t *testing.T) {
	// A loose tag outside refs/heads/ is peeled by one cat-file call.
	files := map[string]string{"refs/tags/t": oidA + "\n", "refs/heads/main": oidA + "\n"}
	run := func(body, code string) ([]Ref, error) {
		g := layout(t, files)
		g.Git = fakeGit(t, body, code)
		g.NoNativeObjects = true // the scripted cat-file is the subject
		return native(t, g)
	}
	peeled := func(refs []Ref, name string) string {
		for _, r := range refs {
			if r.Name == name {
				return r.Peeled
			}
		}
		return "?"
	}
	got, err := run(oidB+"\\n", "0")
	if err != nil || peeled(got, "refs/tags/t") != oidB || peeled(got, "refs/heads/main") != "" {
		t.Fatalf("peeled: %+v %v", got, err)
	}
	got, err = run(oidA+"\\n", "0") // a commit: its peel is itself, recorded as none
	if err != nil || peeled(got, "refs/tags/t") != "" {
		t.Fatalf("commit: %+v %v", got, err)
	}
	if _, err := run("missing\\n", "0"); !errors.Is(err, errUnsupported) {
		t.Fatalf("missing object: %v", err)
	}
	if _, err := run("\\n", "0"); !errors.Is(err, errUnsupported) {
		t.Fatalf("empty answer: %v", err)
	}
	if _, err := run(oidB+"\\n"+oidB+"\\n", "0"); err == nil || errors.Is(err, errUnsupported) {
		t.Fatalf("two answers for one ref: %v", err)
	}
	got, err = run(oidB+"\\n", "1")
	if err == nil || got != nil || errors.Is(err, errUnsupported) {
		t.Fatalf("git failing: %+v %v", got, err)
	}
}
