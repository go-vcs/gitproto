package packfile

import (
	"errors"
	"strings"
	"testing"
)

// Every row sits on one side of one guard of ParseObject: the row right
// before or after it is accepted, this one is refused (or the reverse).
func TestParseObjectGuards(t *testing.T) {
	zero := strings.Repeat("0", 40)
	tid := "tree " + zero + "\n"
	ident := "A <a@b.c> 1700000000 +0000"
	au := "author " + ident + "\n"
	cm := "committer " + ident + "\n"
	commit := func(s string) string { return tid + s }
	blobEnt := func(mode, name string) string { return mode + " " + name + "\x00" + strings.Repeat("\x01", 20) }
	tagHead := "object " + zero + "\ntype commit\n"

	cases := []struct {
		name string
		typ  Type
		data string
		want string // "" accepted, else a substring of the refusal
	}{
		{"commit ok", Commit, commit(au + cm + "\nm"), ""},
		{"commit tree without LF", Commit, "tree " + zero, "first line"},
		{"commit uppercase tree id", Commit, "tree " + strings.ToUpper(strings.Repeat("a", 40)) + "\n" + au + cm, "tree id"},
		{"commit short tree id", Commit, "tree " + zero[:39] + "\n" + au + cm, "tree id"},
		{"commit parent uppercase", Commit, commit("parent " + strings.Repeat("A", 40) + "\n" + au + cm), "parent id"},
		{"commit parent short", Commit, commit("parent " + zero[:39] + "\n" + au + cm), "parent id"},
		{"commit parent ok", Commit, commit("parent " + zero + "\n" + au + cm), ""},
		{"commit author without LF", Commit, commit("author " + ident), "author"},
		{"commit committer without LF", Commit, commit(au + "committer " + ident), "committer"},
		{"commit no committer", Commit, commit(au + "\nm\n"), "committer"},
		{"ident without space before <", Commit, commit("author A<a@b.c> 1 +0000\n" + cm), "author"},
		{"ident with no name", Commit, commit("author <a@b.c> 1 +0000\n" + cm), ""},
		{"ident > inside the name", Commit, commit("author A> <a@b.c> 1 +0000\n" + cm), "author"},
		{"ident < inside the email", Commit, commit("author A <a<b.c> 1 +0000\n" + cm), "author"},
		{"ident > before <", Commit, commit("author A > <a@b.c> 1 +0000\n" + cm), "author"},
		{"ident no space after >", Commit, commit("author A <a@b.c>1 +0000\n" + cm), "author"},
		{"ident no date", Commit, commit("author A <a@b.c> \n" + cm), "author"},
		{"ident no zone", Commit, commit("author A <a@b.c> 1\n" + cm), "author"},
		{"ident date zero", Commit, commit("author A <a@b.c> 0 +0000\n" + cm), ""},
		{"ident date leading zero", Commit, commit("author A <a@b.c> 01 +0000\n" + cm), "author"},
		{"ident date 20 digits", Commit, commit("author A <a@b.c> " + strings.Repeat("1", 20) + " +0000\n" + cm), ""},
		{"ident date 21 digits", Commit, commit("author A <a@b.c> " + strings.Repeat("1", 21) + " +0000\n" + cm), "author"},
		{"ident date letter", Commit, commit("author A <a@b.c> 1x +0000\n" + cm), "author"},
		{"ident date slash", Commit, commit("author A <a@b.c> 1/ +0000\n" + cm), "author"},
		{"ident date colon", Commit, commit("author A <a@b.c> 1: +0000\n" + cm), "author"},
		{"ident zone sign", Commit, commit("author A <a@b.c> 1 *0000\n" + cm), "author"},
		{"ident zone minus", Commit, commit("author A <a@b.c> 1 -0130\n" + cm), ""},
		{"ident zone short", Commit, commit("author A <a@b.c> 1 +000\n" + cm), "author"},
		{"ident zone long", Commit, commit("author A <a@b.c> 1 +00000\n" + cm), "author"},
		{"ident zone letter", Commit, commit("author A <a@b.c> 1 +00x0\n" + cm), "author"},
		{"ident zone slash", Commit, commit("author A <a@b.c> 1 +00/0\n" + cm), "author"},
		{"ident zone colon", Commit, commit("author A <a@b.c> 1 +00:0\n" + cm), "author"},

		{"tag ok", Tag, tagHead + "tag v1\ntagger " + ident + "\n\nm", ""},
		{"tag without tagger", Tag, tagHead + "tag v1\n\nm", ""},
		{"tag object without LF", Tag, "object " + zero, "object line"},
		{"tag object short id", Tag, "object " + zero[:39] + "\ntype commit\ntag v1\n", "object id"},
		{"tag type without LF", Tag, "object " + zero + "\ntype commit", "type line"},
		{"tag unknown type", Tag, "object " + zero + "\ntype nope\ntag v1\n", "target type"},
		{"tag type tree", Tag, "object " + zero + "\ntype tree\ntag v1\n", ""},
		{"tag type blob", Tag, "object " + zero + "\ntype blob\ntag v1\n", ""},
		{"tag type tag", Tag, "object " + zero + "\ntype tag\ntag v1\n", ""},
		{"tag line without LF", Tag, tagHead + "tag v1", "tag line"},
		{"tag empty name", Tag, tagHead + "tag \n", "tag line"},
		{"tag name with space", Tag, tagHead + "tag a b\n", ""},
		{"tag name with US", Tag, tagHead + "tag a\x1fb\n", "control"},
		{"tag name with DEL", Tag, tagHead + "tag a\x7fb\n", "control"},
		{"tag name with tilde", Tag, tagHead + "tag a~b\n", ""},
		{"tag bad tagger", Tag, tagHead + "tag v1\ntagger nobody\n", "tagger"},

		{"tree ok", Tree, blobEnt("100644", "a") + blobEnt("40000", "b"), ""},
		{"tree file then dir of one name", Tree, blobEnt("100644", "a") + blobEnt("40000", "a"), "duplicate"},
		{"tree dir then file of one name", Tree, blobEnt("40000", "a") + blobEnt("100644", "a"), "duplicate"},
		{"tree same file twice", Tree, blobEnt("100644", "a") + blobEnt("100644", "a"), "duplicate"},
		{"tree unsorted", Tree, blobEnt("100644", "b") + blobEnt("100644", "a"), "not sorted"},
		{"tree prefix order", Tree, blobEnt("100644", "a") + blobEnt("100644", "a-"), ""},
		{"tree dir sorts as name/", Tree, blobEnt("40000", "a") + blobEnt("100644", "a-"), "not sorted"},
		{"tree .GIT", Tree, blobEnt("100644", ".GIT"), "forbidden"},
		{"tree git~1", Tree, blobEnt("100644", "GIT~1"), "forbidden"},
		{"tree .gitx", Tree, blobEnt("100644", ".gitx"), ""},
		{"tree .gi", Tree, blobEnt("100644", ".gi"), ""},
		{"tree ..", Tree, blobEnt("100644", ".."), "forbidden"},
	}
	for _, c := range cases {
		_, err := ParseObject(c.typ, []byte(c.data))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want a refusal naming %q, got %v", c.name, c.want, err)
		}
	}
	if _, ok := hexID([]byte(strings.Repeat("g", 40))); ok {
		t.Error("hexID accepted non-hex")
	}
}
