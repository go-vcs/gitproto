package packfile

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The tree link of a commit and the object link of a tag are refused at the
// limit, and one below it they are stored.
func TestCommitAndTagLinksStopAtTheLimit(t *testing.T) {
	tree := strings.Repeat("a", 40)
	ident := " A <a@b> 1 +0000\n"
	commit := []byte("tree " + tree + "\nauthor" + ident + "committer" + ident + "\nm\n")
	withParent := []byte("tree " + tree + "\nparent " + tree + "\nauthor" + ident + "committer" + ident + "\nm\n")
	tagObj := []byte("object " + tree + "\ntype commit\ntag t\ntagger" + ident + "\nm\n")
	for _, c := range []struct {
		name  string
		typ   Type
		data  []byte
		links int
	}{
		{"commit", Commit, commit, 1},
		{"commit with a parent", Commit, withParent, 2},
		{"tag", Tag, tagObj, 1},
	} {
		for max := 0; max <= c.links; max++ {
			s := &linkSink{b: &budget{maxLive: 1 << 30, maxInfl: 1 << 30}, max: max}
			err := parseInto(c.typ, c.data, s)
			if max < c.links {
				if !errors.Is(err, ErrLimit) {
					t.Errorf("%s with room for %d links: %v, want ErrLimit", c.name, max, err)
				}
				continue
			}
			if err != nil || len(s.links) != c.links {
				t.Errorf("%s with room for %d links: %v, %d stored", c.name, max, err, len(s.links))
			}
		}
	}
}

// Names that only look like ".git" or ".gitmodules" to a looser reading.
func TestDotGitNamesAreExact(t *testing.T) {
	for _, c := range []struct {
		name string
		got  bool
		want bool
	}{
		{"hfs xgit", hfsDotGeneric("xgit", "git"), false},
		{"hfs .git", hfsDotGeneric(".git", "git"), true},
		{"ntfs slash before a backslash", isNTFSDotGit("a/\\.git"), false},
		{"ntfs backslash", isNTFSDotGit("a\\.git"), true},
		{"ntfs short name, a non digit after the tilde", isNTFSDotGitmodules("gi~12x  "), false},
		{"ntfs short name, digits", isNTFSDotGitmodules("gi7eba~1"), true},
	} {
		if c.got != c.want {
			t.Errorf("%s: %v, want %v", c.name, c.got, c.want)
		}
	}
}

// A base the store does not hold is "not found", whatever the budget left: it
// is not a limit.
func TestMissingThinBaseIsNotALimit(t *testing.T) {
	var p packBuilder
	st := mapStore{}
	p.thin(st, pattern(2000, 9), []byte("x"))
	// The store says it holds the base, then does not have it when read.
	_, _, err := index(t, fastPack(p.objs), vanishingStore{st}, Limits{MaxObjectBytes: 1 << 20, MaxLiveBytes: 1 << 20})
	if err == nil || errors.Is(err, ErrLimit) || !errors.Is(err, ErrMissingBase) {
		t.Fatalf("err = %v, want ErrMissingBase and not ErrLimit", err)
	}
}

// vanishingStore reports every object of its map and reads none.
type vanishingStore struct{ mapStore }

func (v vanishingStore) Read(context.Context, ID, int) (Type, []byte, error) {
	return 0, nil, ErrNotFound
}
