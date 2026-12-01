package packfile

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The code points used below, written as bytes so that no editor or tool can
// turn them into invisible characters in the source:
//
//	zwnj U+200C, zwj U+200D, lrm U+200E, lre U+202A, iss U+206A, bom U+FEFF,
//	shy U+00AD, dotless i U+0131, dotted I U+0130, g acute U+01F5,
//	combining acute U+0301, line separator U+2028.
//
// zwnj, lrm, lre, iss and bom are declared in secreview_test.go.
const zwj = "\xe2\x80\x8d"

// dgNames is every spelling the differential test puts to git: the spellings
// of git's t1450/t7415, the ones the review named, and the edges of
// is_hfs_dotgit (ignorable code points, malformed UTF-8, noncharacters) and of
// is_ntfs_dotgit (trailing dots and spaces, streams, short names).
var dgNames = []string{
	".git", ".GIT", ".Git", ".gitx", "x.git", ".gi", ".", "..", "git", "git~1", "GIT~1", "git~2", "git~10", "git~0",
	".git ", ".git.", ".git . .", ". git", ".git  x", ".git:stream", ".git::$INDEX_ALLOCATION", ".git:", ".git::$DATA",
	".git\\x", ".git\\", "a\\.git", "a\\git~1", "git~1\\x", "git~1 ", "git~1.", "git~1:s", "git~1x", "git~11",
	".g" + zwnj + "it", ".gi" + zwj + "t", ".git" + bom, "." + zwnj + "git", zwnj + ".git", ".git" + lrm, ".gi" + lre + "t",
	".g" + iss + "it", bom + ".git",
	".g\xc2\xadit", ".g\xc4\xb1t", ".G\xc4\xb0T", ".\xc7\xb5it", ".git\xcc\x81", ".git\xe2\x80\xa8",
	".git\xff", ".g\xc0it", ".git\xc0", ".\xe2\x80", ".git\xe2\x80", ".git\xed\xa0\x80", ".git\xf4\x90\x80\x80",
	".git\xef\xbf\xbe", ".git\xef\xbf\xbf", ".\xef\xbf\xbegit", ".g\xf0\x9f\xbf\xbfit",
	".gitmodules", ".GITMODULES", ".GitModules", ".gitmodules ", ".gitmodules.", ".gitmodules:s", ".gitmodules::$DATA",
	".gitmodules\\x", "a\\.gitmodules", ".gitmodule", ".gitmodulesx", "x.gitmodules",
	"gitmod~1", "GITMOD~1", "gitmod~2", "gitmod~3", "gitmod~4", "gitmod~5", "gitmod~9", "gitmod~", "gitmod~1 ", "gitmod~1.", "gitmod~1:s",
	"gi7eba~1", "GI7EBA~1", "gi7eba~2", "gi7eba~9", "gi7eba~10", "gi7eb~1", "gi7eb~10", "gi7ebb~1", "gi7eba~", "gi7eba~1 ",
	".g" + zwnj + "itmodules", ".gitmod" + zwj + "ules", ".gitmodules" + bom, zwnj + ".gitmodules", ".gitmodules\xff", ".gitmod\xc0ules",
}

func dgTree(mode, name string) []byte {
	var b bytes.Buffer
	b.WriteString(mode + " " + name + "\x00")
	b.Write(bytes.Repeat([]byte{0xe6, 0x9d, 0xe2, 0x9b}, 5)[:20])
	return b.Bytes()
}

func dgGit(t *testing.T, dir string, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// TestDotGitMatchesGitFsck puts every name to `git fsck --strict`, as the
// name of a blob entry (git's hasDotgit) and of a symbolic link (git's
// gitmodulesSymlink), and requires isDotGit and isDotGitmodules to agree with
// git on every one.
func TestDotGitMatchesGitFsck(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	if out, err := dgGit(t, repo, "", "init", "-q", "."); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	files := t.TempDir()
	type item struct{ name, kind, path string }
	var items []item
	var list strings.Builder
	for i, n := range dgNames {
		for _, k := range []struct{ kind, mode string }{{"dotgit", "100644"}, {"symlink", "120000"}} {
			p := filepath.Join(files, fmt.Sprintf("t%d-%s", i, k.kind))
			if err := os.WriteFile(p, dgTree(k.mode, n), 0o644); err != nil {
				t.Fatal(err)
			}
			items = append(items, item{n, k.kind, p})
			list.WriteString(p + "\n")
		}
	}
	// The entries point at one blob id that need not exist: fsck reports a
	// missing object once, on its own line, never as a name problem.
	out, err := dgGit(t, repo, list.String(), "hash-object", "-w", "-t", "tree", "--literally", "--stdin-paths")
	if err != nil {
		t.Fatalf("git hash-object: %v\n%s", err, out)
	}
	ids := strings.Fields(out)
	if len(ids) != len(items) {
		t.Fatalf("%d ids for %d trees:\n%s", len(ids), len(items), out)
	}
	fsck, _ := dgGit(t, repo, "", "fsck", "--strict", "--no-dangling", "--no-progress")
	flagged := map[string]string{} // tree id -> its fsck lines
	for _, line := range strings.Split(fsck, "\n") {
		for _, id := range ids {
			if strings.Contains(line, " tree "+id+":") {
				flagged[id] += line + "\n"
			}
		}
	}
	var bad []string
	for i, it := range items {
		lines := flagged[ids[i]]
		var gitSays, we bool
		switch it.kind {
		case "dotgit":
			gitSays, we = strings.Contains(lines, "hasDotgit"), isDotGit(it.name)
		default:
			gitSays = strings.Contains(lines, "hasDotgit") || strings.Contains(lines, "gitmodulesSymlink")
			we = isDotGit(it.name) || isDotGitmodules(it.name)
		}
		// Recent git (Windows runners) refuses ".gitmodules\x" as a link, git
		// 2.43 does not; we refuse it on both (the safe side, documented in
		// isNTFSDotGeneric).
		if it.kind == "symlink" && it.name == ".gitmodules\\x" && we {
			gitSays = true
		}
		if gitSays != we {
			bad = append(bad, fmt.Sprintf("%-8s %q: git %v, we %v\n%s", it.kind, it.name, gitSays, we, lines))
		}
	}
	if len(bad) > 0 {
		t.Errorf("%d of %d names disagree with git fsck --strict:\n%s", len(bad), len(items), strings.Join(bad, "\n"))
	}
	var n int
	for _, id := range ids {
		if flagged[id] != "" {
			n++
		}
	}
	if n < 20 {
		t.Fatalf("only %d of the trees were flagged by git: the oracle read nothing (%q)", n, fsck)
	}
}

// A backslash ends ".gitmodules" as it ends ".git": refused on both git generations.
func TestDotGitmodulesEndsAtABackslash(t *testing.T) {
	for _, n := range []string{".gitmodules\\x", ".gitmodules \\x", "gitmod~1\\x", "gi7eba~1\\x"} {
		if !isDotGitmodules(n) {
			t.Errorf("%q is not refused", n)
		}
	}
	if isDotGitmodules(".gitmodulesx\\y") {
		t.Error("a longer name is refused")
	}
}
