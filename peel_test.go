package gitproto_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto"
)

// Oracle tests of the native object reads (peel.go): the same repository is
// asked through git (NoNativeObjects, NoNativeRefs) and natively, and both
// answers must be equal. The native GitRepo is given a git binary that does not
// exist, so a process it spawned would fail the call: the native answers are
// proven to spawn nothing.

// noGit is a git binary that is not there.
func noGit(t testing.TB) string { return filepath.Join(t.TempDir(), "no-such-git") }

// viaGit is the reference: every question goes to git.
func viaGit(dir string) *gitproto.GitRepo {
	return &gitproto.GitRepo{Dir: dir, NoNativeRefs: true, NoNativeObjects: true}
}

// nativeOnly reads in Go and must not start git.
func nativeOnly(t testing.TB, dir string) *gitproto.GitRepo {
	return &gitproto.GitRepo{Dir: dir, Git: noGit(t)}
}

func tagObject(t *testing.T, dir, target, typ, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tag")
	write(t, p, "object "+target+"\ntype "+typ+"\ntag "+name+"\ntagger t <t@example.org> 1 +0000\n\nmsg\n")
	return git(t, dir, "hash-object", "-t", "tag", "-w", "--literally", p)
}

func TestNativePeelEqualsGitAndSpawnsNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tree := git(t, f.Bare, "rev-parse", f.Main+"^{tree}")
	// Loose refs outside refs/heads/ whose objects are tags, a tag of a tag, a
	// commit and a tree: the cases that need a peel.
	git(t, f.Bare, "update-ref", "refs/tags/loose-tag", f.Tag)
	git(t, f.Bare, "update-ref", "refs/tags/loose-tagtag", f.TagTag)
	git(t, f.Bare, "update-ref", "refs/other/commit", f.Main)
	git(t, f.Bare, "update-ref", "refs/other/tree", tree)
	for _, stage := range []string{"loose objects", "packed objects"} {
		t.Run(stage, func(t *testing.T) {
			want, err := viaGit(f.Bare).Refs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, err := nativeOnly(t, f.Bare).Refs(ctx)
			if err != nil {
				t.Fatalf("native Refs: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("native %+v\nwant   %+v", got, want)
			}
			for _, r := range got {
				if r.Name == "refs/tags/loose-tagtag" && r.Peeled != f.TagTarget {
					t.Errorf("tag of a tag peels to %q, want %q", r.Peeled, f.TagTarget)
				}
			}
		})
		git(t, f.Bare, "repack", "-a", "-d", "-q") // the second stage reads packs
	}
}

func TestNativeCommonCommitsEqualsGitAndSpawnsNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tree := git(t, f.Bare, "rev-parse", f.Main+"^{tree}")
	blob := git(t, f.Bare, "rev-parse", f.Main+":f.txt")
	absent := strings.Repeat("1", 40)
	ids := []string{f.Topic, absent, tree, f.Main, blob, f.Tag, f.Main, f.TagTag}
	for _, stage := range []string{"loose objects", "packed objects"} {
		want, err := viaGit(f.Bare).CommonCommits(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		got, err := nativeOnly(t, f.Bare).CommonCommits(ctx, ids)
		if err != nil {
			t.Fatalf("%s: native CommonCommits: %v", stage, err)
		}
		if !reflect.DeepEqual(got, want) || len(got) != 3 {
			t.Fatalf("%s: native %v, git %v (want topic, main, main in input order)", stage, got, want)
		}
		git(t, f.Bare, "repack", "-a", "-d", "-q")
	}
	if _, err := nativeOnly(t, f.Bare).CommonCommits(ctx, []string{"--all"}); err == nil {
		t.Error("an invalid id was accepted")
	}
}

// A tag whose target is missing, or whose type header lies, is answered as git
// answers it (here: the same outcome through both paths).
func TestNativePeelOfBrokenTagsEqualsGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	dangling := tagObject(t, f.Bare, strings.Repeat("2", 40), "commit", "dangling")
	lying := tagObject(t, f.Bare, f.Main, "tree", "lying")
	git(t, f.Bare, "update-ref", "refs/tags/dangling", dangling)
	git(t, f.Bare, "update-ref", "refs/tags/lying", lying)
	want, werr := viaGit(f.Bare).Refs(ctx)
	got, gerr := (&gitproto.GitRepo{Dir: f.Bare}).Refs(ctx)
	if (werr == nil) != (gerr == nil) {
		t.Fatalf("git: %v; native: %v", werr, gerr)
	}
	if werr == nil && !reflect.DeepEqual(got, want) {
		t.Fatalf("native %+v\nwant   %+v", got, want)
	}
}

// An object only in an alternate is not read by odb (it refuses alternates), so
// git answers; the answer is still git's.
func TestObjectOnlyInAnAlternateIsAnsweredByGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other.git")
	git(t, filepath.Dir(other), "init", "-q", "--bare", other)
	write(t, filepath.Join(other, "objects", "info", "alternates"), filepath.Join(f.Bare, "objects")+"\n")
	ids := []string{f.Main, f.Tag}
	got, err := (&gitproto.GitRepo{Dir: other}).CommonCommits(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	want, err := viaGit(other).CommonCommits(ctx, ids)
	if err != nil || len(want) != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("alternate: got %v, git %v (%v)", got, want, err)
	}
	// And without the process the answer is a refusal, never a silent "absent".
	if got, err := nativeOnly(t, other).CommonCommits(ctx, ids); err == nil {
		t.Fatalf("an alternate was answered natively without git: %v", got)
	}
}

// The same, for an alternate added once the GitRepo has opened its object store:
// the next call sees the objects, as git does (go-vcs/gitproto#56).
func TestAlternateAddedAfterTheFirstCallIsAnsweredByGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other.git")
	git(t, filepath.Dir(other), "init", "-q", "--bare", other)
	ids := []string{f.Main, f.Tag}
	g, native := &gitproto.GitRepo{Dir: other}, nativeOnly(t, other)
	defer g.Close()
	defer native.Close()
	for name, r := range map[string]*gitproto.GitRepo{"with git": g, "native only": native} {
		if got, err := r.CommonCommits(ctx, ids); err != nil || len(got) != 0 {
			t.Fatalf("%s, before the alternate: %v, %v; want none", name, got, err)
		}
	}

	write(t, filepath.Join(other, "objects", "info", "alternates"), filepath.Join(f.Bare, "objects")+"\n")
	want, err := viaGit(other).CommonCommits(ctx, ids)
	if err != nil || len(want) != 1 {
		t.Fatalf("git: %v, %v; want one commit", want, err)
	}
	if got, err := g.CommonCommits(ctx, ids); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("CommonCommits: got %v (%v), git %v", got, err, want)
	}
	if got, err := native.CommonCommits(ctx, ids); err == nil {
		t.Errorf("answered natively without git, ignoring the alternate: %v", got)
	}

	git(t, other, "update-ref", "refs/tags/borrowed", f.Tag)
	wantRefs, err := viaGit(other).Refs(ctx)
	if err != nil || len(wantRefs) == 0 {
		t.Fatalf("git Refs: %+v, %v", wantRefs, err)
	}
	if got, err := g.Refs(ctx); err != nil || !reflect.DeepEqual(got, wantRefs) {
		t.Errorf("Refs: got %+v (%v)\ngit %+v", got, err, wantRefs)
	}
}

// git reads blanks before a "#" in objects/info/alternates as a path (only a "#"
// in column 0 is a comment). A commit that exists only in such an alternate is
// answered as git answers it, never as absent.
func TestAlternateWithBlanksBeforeHashIsAPath(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range []string{" #alt", "\t#alt", "  #alt"} {
		t.Run(strings.ReplaceAll(name, "\t", "tab"), func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(name, "\t") {
				t.Skip("a tab is not valid in an NTFS name: no such directory can exist, so no alternate can name it")
			}
			other := filepath.Join(t.TempDir(), "other.git")
			git(t, filepath.Dir(other), "init", "-q", "--bare", other)
			if err := os.Symlink(filepath.Join(f.Bare, "objects"), filepath.Join(other, "objects", name)); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(other, "objects", "info", "alternates"), name+"\n")
			ids := []string{f.Main, f.Tag}
			want, err := viaGit(other).CommonCommits(ctx, ids)
			if err != nil || len(want) != 1 {
				t.Fatalf("git: %v %v", want, err)
			}
			got, err := (&gitproto.GitRepo{Dir: other}).CommonCommits(ctx, ids)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v (%v), git %v", got, err, want)
			}
			if got, err := nativeOnly(t, other).CommonCommits(ctx, ids); err == nil {
				t.Fatalf("native answered %v without git, ignoring the alternate", got)
			}
		})
	}
}

// A tag git cannot parse (no "tag " header, or under 64 bytes) fails Refs in git;
// it fails here too instead of being listed with a peeled id.
func TestNativePeelOfUnparsableTagsEqualsGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for name, body := range map[string]string{
		"no tag header": "object " + f.Main + "\ntype commit\n\nmessage that is long enough to pass sixty-four bytes\n",
		"short":         "object " + f.Main + "\ntype commit\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "tag")
			write(t, p, body)
			id := git(t, f.Bare, "hash-object", "-t", "tag", "-w", "--literally", p)
			ref := filepath.Join(f.Bare, "refs", "tags", "bad")
			write(t, ref, id+"\n") // update-ref refuses an object it cannot parse
			defer os.Remove(ref)
			want, werr := viaGit(f.Bare).Refs(ctx)
			got, gerr := (&gitproto.GitRepo{Dir: f.Bare}).Refs(ctx)
			if werr == nil {
				t.Skipf("this git lists the tag: %v", want)
			}
			if gerr == nil {
				t.Fatalf("git fails (%v) but native listed %+v", werr, got)
			}
		})
	}
}

// A truncated loose commit at a tag ref: git fails Refs (it parses what it lists);
// the native path must not list it on the strength of a header read.
func TestNativeRefsOfTruncatedLooseCommitEqualsGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "c")
	write(t, p, "tree "+git(t, f.Bare, "rev-parse", f.Main+"^{tree}")+"\nauthor a <a@b> 1 +0000\ncommitter a <a@b> 1 +0000\n\n"+strings.Repeat("padding ", 200)+"\n")
	id := git(t, f.Bare, "hash-object", "-t", "commit", "-w", "--literally", p)
	loose := filepath.Join(f.Bare, "objects", id[:2], id[2:])
	raw, err := os.ReadFile(loose)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose, raw[:len(raw)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.Bare, "refs", "tags", "trunc"), id+"\n")
	_, werr := viaGit(f.Bare).Refs(ctx)
	got, gerr := (&gitproto.GitRepo{Dir: f.Bare}).Refs(ctx)
	if werr == nil {
		t.Skip("this git lists a truncated commit")
	}
	if gerr == nil {
		t.Fatalf("git fails (%v) but native listed %+v", werr, got)
	}
}

// A chain of tags deeper than the bound is git's to peel.
func TestDeepTagChainIsPeeledByGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	cur := f.Tag
	for i := 0; i < 70; i++ {
		cur = tagObject(t, f.Bare, cur, "tag", "link"+strconv.Itoa(i))
	}
	git(t, f.Bare, "update-ref", "refs/tags/deep", cur)
	got, err := (&gitproto.GitRepo{Dir: f.Bare}).Refs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, err := viaGit(f.Bare).Refs(ctx)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("deep chain: native %+v, git %+v (%v)", got, want, err)
	}
	for _, r := range got {
		if r.Name == "refs/tags/deep" && r.Peeled != f.TagTarget {
			t.Errorf("deep chain peels to %q, want %q", r.Peeled, f.TagTarget)
		}
	}
}

// A config that names a promisor remote is refused by the native read too, as
// it is before any git process.
func TestNativeReadHonoursTheConfigRefusal(t *testing.T) {
	f := newFixture(t)
	git(t, f.Bare, "config", "remote.origin.promisor", "true")
	if _, err := nativeOnly(t, f.Bare).CommonCommits(context.Background(), []string{f.Main}); err == nil {
		t.Fatal("a promisor config was read natively")
	}
	git(t, f.Bare, "update-ref", "refs/tags/loose-tag", f.Tag)
	if _, err := (&gitproto.GitRepo{Dir: f.Bare, Git: noGit(t)}).Refs(context.Background()); err == nil {
		t.Fatal("a promisor config was peeled natively")
	}
}
