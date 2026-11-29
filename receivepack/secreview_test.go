package receivepack

// Regression tests for the findings of the security review of the pull
// request.

import (
	"bytes"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/pktline"
)

// CheckRefName agrees with git receive-pack: a name that git check-ref-format
// refuses is refused, and so is a ref directly under refs/ (receive-pack's
// "funny refname", which `git check-ref-format` accepts with --allow-onelevel
// only for the part after refs/).
func TestRefNameVersusGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	names := []string{
		"refs/heads/a", "refs/heads/A", "refs/heads/a.lock", "refs/heads/a.lock/b",
		"refs/heads/.a", "refs/heads/a/.b", "refs/heads/a..b", "refs/heads/@", "refs/heads/a@{b", "refs/heads/@{",
		"refs/heads/-a", "refs/heads/a.", "refs/heads/a./b", "refs/heads/a//b", "refs/heads/a/", "refs//heads/a",
		"refs/heads/HEAD", "refs/heads/a.LOCK", "refs/heads/a.lockx", "refs/", "refs", "refs/.",
		"refs/heads/\xff\xfe", "refs/heads/é", "refs/heads/a‮b", "refs/heads/a\u0085b",
		"refs/heads/" + strings.Repeat("a", 300),
	}
	for b := 1; b < 256; b++ {
		names = append(names, "refs/heads/a"+string([]byte{byte(b)})+"c", "refs/heads/"+string([]byte{byte(b)})+"c", "refs/heads/c"+string([]byte{byte(b)}))
	}
	for _, n := range names {
		git := exec.Command("git", "check-ref-format", n).Run() == nil
		if ours := CheckRefName(n) == nil; ours && !git {
			t.Errorf("accepted by CheckRefName, refused by git check-ref-format: %q", n)
		}
	}
	for _, n := range []string{"refs/stash", "refs/x", "refs/tags", "refs/notes"} {
		if CheckRefName(n) == nil {
			t.Errorf("%q: a one-level ref under refs/ is refused by git receive-pack", n)
		}
	}
	for _, n := range []string{"heads/a", "refs", "refs/", "HEAD", ""} {
		if CheckRefName(n) == nil {
			t.Errorf("%q accepted", n)
		}
	}
	for _, n := range []string{"refs/heads/x", "refs/tags/v1", "refs/notes/commits", "refs/a/b/c"} {
		if err := CheckRefName(n); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
}

func cmdList(lines ...string) *pktline.Reader {
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for i, l := range lines {
		if i == 0 {
			l += "\x00report-status"
		}
		w.Text(l)
	}
	w.Flush()
	return pktline.NewReader(&b)
}

// A file and a directory of the same name cannot both be created.
func TestFileDirectoryConflictRefused(t *testing.T) {
	for _, p := range [][2]string{
		{"refs/heads/a", "refs/heads/a/b"},
		{"refs/heads/a/b", "refs/heads/a"},
		{"refs/heads/a/b/c", "refs/heads/a"},
		{"refs/heads/a", "refs/heads/a/b/c"},
	} {
		_, err := Parse(cmdList(ZeroID+" "+idA+" "+p[0], ZeroID+" "+idA+" "+p[1]), Limits{})
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			t.Errorf("%q and %q: %v", p[0], p[1], err)
		}
	}
	// Siblings and prefixes that are not directories are fine.
	req, err := Parse(cmdList(ZeroID+" "+idA+" refs/heads/a", ZeroID+" "+idA+" refs/heads/ab", ZeroID+" "+idA+" refs/heads/a-b/c", ZeroID+" "+idA+" refs/heads/b/c"), Limits{})
	if err != nil || len(req.Commands) != 4 {
		t.Fatalf("%v", err)
	}
}

func TestFoldCollision(t *testing.T) {
	for _, p := range [][2]string{
		{"refs/heads/main", "refs/heads/Main"},
		{"refs/heads/é", "refs/heads/é"}, // NFC and NFD
		{"refs/heads/É", "refs/heads/é"},
	} {
		req, err := Parse(cmdList(ZeroID+" "+idA+" "+p[0], ZeroID+" "+idA+" "+p[1]), Limits{})
		if err != nil {
			t.Fatalf("%q %q: %v", p[0], p[1], err)
		}
		if a, b, ok, _ := req.FoldCollision(); !ok || a != p[0] || b != p[1] {
			t.Errorf("%q %q: collision %q %q %v", p[0], p[1], a, b, ok)
		}
	}
	req, err := Parse(cmdList(ZeroID+" "+idA+" refs/heads/a", ZeroID+" "+idA+" refs/heads/b"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := req.FoldCollision(); ok {
		t.Error("distinct refs reported as colliding")
	}
	if FoldKey("refs/heads/É") != FoldKey("refs/heads/é") {
		t.Error("FoldKey")
	}
}

// Parse refuses limits that Validate refuses.
func TestParseValidatesLimits(t *testing.T) {
	_, err := Parse(cmdList(ZeroID+" "+idA+" refs/heads/a"), Limits{MaxCommands: -1})
	if err == nil {
		t.Fatal("negative limit accepted")
	}
	var pe *ProtocolError
	if errors.As(err, &pe) {
		t.Fatalf("a caller's mistake is not a protocol error: %v", err)
	}
}

// A ref that does not fit a pkt-line is an error, never a silently shorter
// report.
func TestReportLongRef(t *testing.T) {
	var out bytes.Buffer
	long := "refs/heads/" + strings.Repeat("a", 70000)
	err := WriteReport(&out, Capabilities{ReportStatus: true}, &Report{Results: []RefResult{{Ref: long}, {Ref: "refs/heads/b"}}})
	if err == nil {
		t.Fatalf("wrote %d bytes", out.Len())
	}
	if out.Len() != 0 {
		t.Errorf("wrote %d bytes of an incomplete report", out.Len())
	}
	out.Reset()
	if err := WriteReport(&out, Capabilities{ReportStatus: true, SideBand64k: true}, &Report{Results: []RefResult{{Ref: long}}}); err == nil || out.Len() != 0 {
		t.Fatalf("side-band: err=%v, %d bytes", err, out.Len())
	}
}
