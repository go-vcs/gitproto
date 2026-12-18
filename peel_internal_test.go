package gitproto

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

type fakeObj struct {
	t    packfile.Type
	data string
}

// fakeStore is an objectStore over a map; readErr fails every Read.
type fakeStore struct {
	objs    map[packfile.ID]fakeObj
	readErr error
	typeErr error
	reads   int
	types   int
}

var errRunaway = errors.New("runaway: the walk did not stop")

func (f *fakeStore) Type(_ context.Context, id packfile.ID) (packfile.Type, bool, error) {
	f.types++
	if f.typeErr != nil {
		return 0, false, f.typeErr
	}
	if f.types > 10000 { // a missing depth bound would loop here for ever
		return 0, false, errRunaway
	}
	o, ok := f.objs[id]
	return o.t, ok, nil
}

func (f *fakeStore) Read(_ context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	f.reads++
	if f.readErr != nil {
		return 0, nil, f.readErr
	}
	o, ok := f.objs[id]
	if !ok {
		return 0, nil, packfile.ErrNotFound
	}
	if len(o.data) > max {
		return 0, nil, packfile.ErrLimit
	}
	return o.t, []byte(o.data), nil
}

func oidN(n int) string { return fmt.Sprintf("%040x", n) }

func pid(t *testing.T, s string) packfile.ID {
	t.Helper()
	id, err := packfile.ParseID(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func tagOf(target, typ string) string {
	return "object " + target + "\ntype " + typ + "\ntag t\n\nm\n"
}

func TestPeelTag(t *testing.T) {
	ctx := context.Background()
	commit, t1, t2 := oidN(1), oidN(2), oidN(3)
	s := &fakeStore{objs: map[packfile.ID]fakeObj{
		pid(t, commit): {packfile.Commit, "x"},
		pid(t, t1):     {packfile.Tag, tagOf(commit, "commit")},
		pid(t, t2):     {packfile.Tag, tagOf(t1, "tag")},
	}}
	for _, c := range []struct {
		name, id, want string
		found          bool
	}{
		{"a commit is its own peel", commit, commit, true},
		{"one tag", t1, commit, true},
		{"a tag of a tag", t2, commit, true},
		{"absent", oidN(99), "", false},
	} {
		got, found, err := peelTag(ctx, s, c.id)
		if err != nil || found != c.found || got != c.want {
			t.Errorf("%s: %q %v %v", c.name, got, found, err)
		}
	}
	// A commit costs ONE bounded Read: git parses (and so reads) the object it
	// lists, so a truncated one fails the way it fails there.
	s.reads = 0
	if _, _, err := peelTag(ctx, s, commit); err != nil || s.reads != 1 {
		t.Errorf("reading a commit: %d reads, %v", s.reads, err)
	}
}

func TestPeelTagRefusals(t *testing.T) {
	ctx := context.Background()
	commit, a, b := oidN(1), oidN(2), oidN(3)
	for name, tc := range map[string]struct {
		objs    map[packfile.ID]fakeObj
		readErr error
		id      string
	}{
		"a type header that lies": {map[packfile.ID]fakeObj{
			pid(t, commit): {packfile.Commit, "x"}, pid(t, a): {packfile.Tag, tagOf(commit, "tree")},
		}, nil, a},
		"a cycle (only a collision makes one)": {map[packfile.ID]fakeObj{
			pid(t, a): {packfile.Tag, tagOf(b, "tag")}, pid(t, b): {packfile.Tag, tagOf(a, "tag")},
		}, nil, a},
		"a tag over the size bound": {map[packfile.ID]fakeObj{
			pid(t, a): {packfile.Tag, tagOf(commit, "commit") + strings.Repeat("x", maxTagBytes)},
		}, nil, a},
		"a tag without headers": {map[packfile.ID]fakeObj{pid(t, a): {packfile.Tag, "garbage"}}, nil, a},
		"a read error":          {map[packfile.ID]fakeObj{pid(t, a): {packfile.Tag, tagOf(commit, "commit")}}, errors.New("boom"), a},
	} {
		s := &fakeStore{objs: tc.objs, readErr: tc.readErr}
		if got, found, err := peelTag(ctx, s, tc.id); err == nil {
			t.Errorf("%s: answered %q %v", name, got, found)
		}
		if s.reads > maxPeelDepth+1 {
			t.Errorf("%s: %d reads, the depth bound did not hold", name, s.reads)
		}
	}
}

func TestPeelAllAndCommitsNative(t *testing.T) {
	ctx := context.Background()
	commit, tag := oidN(1), oidN(2)
	s := &fakeStore{objs: map[packfile.ID]fakeObj{
		pid(t, commit):  {packfile.Commit, "x"},
		pid(t, tag):     {packfile.Tag, tagOf(commit, "commit")},
		pid(t, oidN(4)): {packfile.Tree, "t"},
	}}
	lines, err := peelAll(ctx, s, []string{tag, oidN(9), commit})
	want := []string{commit, oidN(9) + "^{} missing", commit}
	if err != nil || strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("%v %v", lines, err)
	}
	got, ok := commitsNative(ctx, s, []string{commit, oidN(4), oidN(9), tag, commit})
	if !ok || strings.Join(got, "|") != commit+"|"+commit {
		t.Fatalf("%v %v", got, ok)
	}
}

func FuzzTagTarget(f *testing.F) {
	f.Add([]byte(tagOf(oidN(1), "commit")))
	f.Add([]byte("object " + oidN(1) + "\ntype tag\n"))
	f.Add([]byte("object "))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		id, typ, err := tagTarget(data)
		if err != nil {
			return
		}
		switch typ {
		case packfile.Commit, packfile.Tree, packfile.Blob, packfile.Tag:
		default:
			t.Fatalf("type %d from %q", typ, data)
		}
		if want := "object " + id.String() + "\ntype " + typ.String() + "\n"; !strings.HasPrefix(string(data), want) {
			t.Fatalf("%q does not begin with %q", data, want)
		}
	})
}

func TestPeelAllAndPeelTagAnswerStoreErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	s := &fakeStore{typeErr: boom}
	if _, _, err := peelTag(ctx, s, oidN(1)); !errors.Is(err, boom) {
		t.Errorf("peelTag swallowed a Type error: %v", err)
	}
	if lines, err := peelAll(ctx, s, []string{oidN(1)}); !errors.Is(err, boom) {
		t.Errorf("peelAll swallowed a Type error: %v %v", lines, err)
	}
	if got, ok := commitsNative(ctx, s, []string{oidN(1)}); ok {
		t.Errorf("commitsNative answered %v over a failing store", got)
	}
	tag := oidN(5)
	rs := &fakeStore{readErr: boom, objs: map[packfile.ID]fakeObj{pid(t, tag): {packfile.Tag, tagOf(oidN(1), "commit")}}}
	if _, _, err := peelTag(ctx, rs, tag); !errors.Is(err, boom) {
		t.Errorf("peelTag swallowed a Read error: %v", err)
	}
	if _, _, err := peelTag(ctx, &fakeStore{}, "not-an-id"); err == nil {
		t.Error("peelTag accepted an id that is not 40 hex digits")
	}
	if got, ok := commitsNative(ctx, &fakeStore{}, []string{"not-an-id"}); ok {
		t.Errorf("commitsNative answered %v for an invalid id", got)
	}
	if _, err := peelAll(ctx, &fakeStore{}, []string{"not-an-id"}); err == nil {
		t.Error("peelAll accepted an invalid id")
	}
}

func TestPeelTagCycleIsRefusedByTheDepthBound(t *testing.T) {
	a, b := oidN(2), oidN(3)
	s := &fakeStore{objs: map[packfile.ID]fakeObj{
		pid(t, a): {packfile.Tag, tagOf(b, "tag")}, pid(t, b): {packfile.Tag, tagOf(a, "tag")},
	}}
	_, _, err := peelTag(context.Background(), s, a)
	if !errors.Is(err, errNativeRefused) {
		t.Fatalf("a cycle ended with %v after %d Type calls, want errNativeRefused", err, s.types)
	}
	if s.types > maxPeelDepth+2 {
		t.Errorf("%d Type calls for a bound of %d", s.types, maxPeelDepth)
	}
}

func TestTagTargetRefusals(t *testing.T) {
	good := oidN(1)
	for name, data := range map[string]string{
		"no object header":      "garbage\n",
		"short id":              "object abc\n",
		"id not terminated":     "object " + good + "x" + "type commit\n",
		"non-hex id":            "object " + strings.Repeat("z", 40) + "\ntype commit\n",
		"no type header":        "object " + good + "\ntag t\n",
		"type name, no keyword": "object " + good + "\ncommit\n",
		"unterminated type":     "object " + good + "\ntype commit",
		"unknown type":          "object " + good + "\ntype bogus\n",
		"object only":           "object " + good + "\n",
		"empty":                 "",
		"type name then no EOL": "object " + good + "\ntype ",
	} {
		if id, typ, err := tagTarget([]byte(data)); !errors.Is(err, errNativeRefused) {
			t.Errorf("%s: %v %v %v", name, id, typ, err)
		}
	}
	if _, typ, err := tagTarget([]byte(tagOf(good, "blob"))); err != nil || typ != packfile.Blob {
		t.Errorf("blob: %v %v", typ, err)
	}
}

// realRepo makes a repository with one commit and one tag of it.
func realRepo(t *testing.T) (dir, commit, tag string) {
	t.Helper()
	dir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("commit", "-q", "--allow-empty", "-m", "x")
	commit = run("rev-parse", "HEAD")
	run("tag", "-a", "-m", "t", "v1")
	tag = run("rev-parse", "v1")
	return dir, commit, tag
}

func TestStoreHolderOpensOnce(t *testing.T) {
	dir, _, _ := realRepo(t)
	g := &GitRepo{Dir: filepath.Join(dir, ".git")}
	h := &storeHolder{g: g}
	defer g.Close()
	first := h.get(context.Background())
	if first == nil {
		t.Fatal("store did not open")
	}
	if h.get(context.Background()) != first {
		t.Error("a second get opened a second store")
	}
}

func TestPeelHeadIsNativeAndHonoursCancel(t *testing.T) {
	dir, commit, tag := realRepo(t)
	noGit := filepath.Join(t.TempDir(), "no-such-git")
	g := &GitRepo{Dir: filepath.Join(dir, ".git"), Git: noGit}
	h := &storeHolder{g: g}
	defer g.Close()
	got, ok, err := g.peelHead(context.Background(), h, tag)
	if err != nil || !ok || got != commit {
		t.Fatalf("peelHead native: %q %v %v", got, ok, err)
	}
	if got, ok, err := g.peelHead(context.Background(), h, oidN(9)); err != nil || ok {
		t.Errorf("an absent HEAD target: %q %v %v", got, ok, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := g.peelHead(ctx, h, tag); err != context.Canceled { // the bare error, not a git failure wrapping it
		t.Errorf("canceled peelHead: %v", err)
	}
	if _, err := g.CommonCommits(ctx, []string{commit}); err != context.Canceled {
		t.Errorf("canceled CommonCommits: %v", err)
	}
	if got, err := g.CommonCommits(context.Background(), []string{commit, tag}); err != nil || len(got) != 1 || got[0] != commit {
		t.Errorf("CommonCommits native: %v %v", got, err)
	}
}
