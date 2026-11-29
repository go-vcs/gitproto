package receivepack

// Follow-ups of round 7: superscript device names, blanks and separators,
// COM0, a one-level name on a delete (git receive-pack.c, update()).

import (
	"bytes"
	"strings"
	"testing"
	"unicode"

	"github.com/go-vcs/gitproto/pktline"
)

func r7cmd(t *testing.T, old, new, ref string) (*Request, error) {
	t.Helper()
	line := old + " " + new + " " + ref + "\x00report-status"
	return Parse(pktline.NewReader(bytes.NewReader(pktCmdsRaw(t, line))), DefaultLimits)
}

func TestR7DeviceNamesBeyondGit(t *testing.T) {
	for _, c := range []string{
		"COM¹", "com²", "Com³", "LPT¹", "lpt²", "LPT³", "COM¹.txt", "lpt³ .x", "COM0", "com0.txt", "x/COM²/y",
	} {
		if err := CheckRefName("refs/heads/" + c); err == nil {
			t.Errorf("accepted refs/heads/%+q", c)
		}
	}
	for _, c := range []string{"COM´", "com¹x", "COM¼", "lptº", "com"} {
		if err := CheckRefName("refs/heads/" + c); err != nil {
			t.Errorf("refused refs/heads/%+q: %v", c, err)
		}
	}
}

func TestR7BlanksAndSeparators(t *testing.T) {
	for _, r := range []rune{
		0x00a0, 0x1680, 0x2000, 0x2005, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x2800, 0x3000,
		0xfff9, 0xfffa, 0xfffb, 0xfffc, 0x0600, 0x06dd, 0x070f, 0x00ad,
	} {
		if err := CheckRefName("refs/heads/main" + string(r)); err == nil {
			t.Errorf("accepted refs/heads/main U+%04X at the end", r)
		}
		if err := CheckRefName("refs/heads/a" + string(r) + "b"); err == nil {
			t.Errorf("accepted refs/heads/a U+%04X b", r)
		}
		if _, err := r6parse("refs/heads/a" + string(r) + "b"); err == nil {
			t.Errorf("Parse accepted U+%04X", r)
		}
	}
	// every Zs, Zl, Zp and Cf code point of the unicode tables (the oracle is
	// the tables, not lookalikeBlank), up to unicode.MaxRune
	tried := 0
	for r := rune(0x80); r <= unicode.MaxRune; r++ {
		if !(r == 0x2800 || r == 0xfffc || unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp, unicode.Cf)) {
			continue
		}
		tried++
		if CheckRefName("refs/heads/a"+string(r)+"b") == nil {
			t.Errorf("accepted U+%04X", r)
		}
	}
	if tried < 100 {
		t.Errorf("only %d code points tried", tried)
	}
	for _, s := range []string{"é", "日本", "ß", "á"} {
		if err := CheckRefName("refs/heads/" + s); err != nil {
			t.Errorf("refused %+q: %v", s, err)
		}
	}
}

// git receive-pack.c update(): check_refname_format(name + 5, is_null_oid(new_oid)
// ? REFNAME_ALLOW_ONELEVEL : 0): a one-level name is allowed on a delete only.
func TestR7DeleteOneLevel(t *testing.T) {
	one, zero := strings.Repeat("1", 40), ZeroID
	req, err := r7cmd(t, one, zero, "refs/stash")
	if err != nil {
		t.Fatalf("delete of refs/stash: %v", err)
	}
	if len(req.Commands) != 1 || req.Commands[0].Ref != "refs/stash" {
		t.Errorf("commands %+v", req.Commands)
	}
	if _, err := r7cmd(t, zero, one, "refs/stash"); err == nil {
		t.Error("create of refs/stash accepted")
	}
	if _, err := r7cmd(t, one, strings.Repeat("2", 40), "refs/stash"); err == nil {
		t.Error("update of refs/stash accepted")
	}
	// the other rules still apply to a delete
	for _, ref := range []string{"refs/", "stash", "refs/stash.lock", "refs/.x", "refs/a b", "refs/nul", "refs/x "} {
		if _, err := r7cmd(t, one, zero, ref); err == nil {
			t.Errorf("delete of %+q accepted", ref)
		}
	}
	if CheckRefName("refs/stash") == nil {
		t.Error("CheckRefName accepts a one-level name")
	}
}
