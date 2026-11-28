package receivepack

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/pktline"
)

// The test binary doubles as a receive-pack server: git push --receive-pack
// runs it, and it answers with this package. It accepts every push (it keeps
// no objects), so the real client's view of our advertisement, our parse of
// its command list and our report are what is under test.
func TestMain(m *testing.M) {
	if out := os.Getenv("RECEIVEPACK_TEST_HELPER"); out != "" {
		os.Exit(helper(out))
	}
	os.Exit(m.Run())
}

func helper(dump string) int {
	if err := Advertise(os.Stdout, []AdvRef{{Name: "refs/heads/old", ID: idA}}, "gitproto-test"); err != nil {
		return 2
	}
	in := bufio.NewReader(os.Stdin)
	req, err := Parse(pktline.NewReader(in), Limits{})
	if err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		return 3
	}
	rest, _ := io.ReadAll(in)
	var sb strings.Builder
	for _, c := range req.Commands {
		sb.WriteString(c.Old + " " + c.New + " " + c.Ref + "\n")
	}
	sb.WriteString("pack:" + string(rest[:min(4, len(rest))]) + "\n")
	os.WriteFile(dump, []byte(sb.String()), 0o600)
	rep := &Report{}
	for _, c := range req.Commands {
		rep.Results = append(rep.Results, RefResult{Ref: c.Ref})
	}
	if err := WriteReport(os.Stdout, req.Caps, rep); err != nil {
		return 4
	}
	return 0
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// TestRealGitPush drives the real git client through the advertisement, the
// command list (with side-band-64k and report-status-v2 negotiated), the pack
// and the report.
func TestRealGitPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	if os.Getenv("GITPROTO_NO_INTEROP") != "" {
		t.Skip()
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, "f"), []byte("x\n"), 0o600)
	git(t, work, "add", "f")
	git(t, work, "commit", "-q", "-m", "one")
	dump := filepath.Join(t.TempDir(), "dump")
	t.Setenv("RECEIVEPACK_TEST_HELPER", dump)
	git(t, work, "push", "--receive-pack="+self, "-o", "hello", "."+string(filepath.Separator)+"x.git", "main:refs/heads/main")
	got, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte(" refs/heads/main\n")) || !bytes.Contains(got, []byte("pack:PACK")) {
		t.Fatalf("helper saw %q", got)
	}
}
