package gitconfig

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// git is an oracle only: `git config --file F --list -z` and `--type=...
// --get`, in a lean environment (no system or global config).

func gitEnv() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"LC_ALL=C",
	}
}

func needGit(t testing.TB) {
	t.Helper()
	if testing.Short() {
		t.Skip("oracle test skipped under -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
}

func runGit(t testing.TB, args ...string) (out []byte, ok bool) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = gitEnv()
	cmd.Stdin = nil
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("running git: %v", err)
	}
	return so.Bytes(), err == nil
}

func writeFile(t testing.TB, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// oracleList returns git's view of data: one "name\x00value" or "name" string
// per variable, and whether git accepted the file.
func oracleList(t testing.TB, data []byte) ([]string, bool) {
	t.Helper()
	out, ok := runGit(t, "config", "--file", writeFile(t, data), "--list", "-z")
	if !ok {
		return nil, false
	}
	var l []string
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		name, val, has := bytes.Cut(rec, []byte{'\n'})
		if has {
			l = append(l, string(name)+"\x00="+string(val))
		} else {
			l = append(l, string(name))
		}
	}
	return l, true
}

func ourList(c *Config) []string {
	var l []string
	for _, e := range c.Entries {
		if e.HasValue {
			l = append(l, e.Name()+"\x00="+e.Value)
		} else {
			l = append(l, e.Name())
		}
	}
	return l
}

// compareWithGit fails when we and git disagree about data. Inputs that hold a
// NUL byte are refused by us on purpose (git truncates at it) and skipped.
func compareWithGit(t testing.TB, data []byte) {
	t.Helper()
	if bytes.IndexByte(data, 0) >= 0 {
		return
	}
	theirs, gitOK := oracleList(t, data)
	cfg, err := ParseBytes(data, Limits{MaxEntries: 1 << 20})
	switch {
	case err != nil && !errors.Is(err, ErrSyntax):
		t.Fatalf("%q: unexpected error %v", data, err)
	case err != nil && gitOK:
		t.Fatalf("%q: we refuse (%v), git accepts %q", data, err, theirs)
	case err == nil && !gitOK:
		t.Fatalf("%q: we accept %q, git refuses", data, ourList(cfg))
	case err == nil:
		if got := ourList(cfg); fmt.Sprintf("%q", got) != fmt.Sprintf("%q", theirs) {
			t.Fatalf("%q:\n ours %q\n git  %q", data, got, theirs)
		}
	}
}

// oracleInputs are shapes where git's rules are subtle; each is also a fuzz
// seed and is written to the committed corpus.
var oracleInputs = []string{
	"[core]\n\tbare = true\n",
	"[core]\nbare\n",
	"[core]\nbare =\n",
	"[CoRe]\nBaRe = x\n",
	"[remote \"Origin\"]\nurl = u\n",
	"[remote.Origin]\nurl = u\n",
	"[remote.a.b]\nurl = u\n",
	"[a \"\"]\nk = 1\n",
	"[a \"x\\\"y\\\\z\\q\"]\nk=1\n",
	"[a  \"two spaces\"]\nk=1\n",
	"[a\t\"tab\"]\nk=1\n",
	"[ a ]\nk=1\n",
	"[]\nk=1\n",
	"[.a]\nk=1\n",
	"[a.]\nk=1\n",
	"[a-b.c-d]\nk-e=1\n",
	"[a] k = v\n",
	"[a] [b] k = v\n",
	"[a]\nk = v [b]\n",
	"# c\n; c\n[a] # c\nk = v # c\nj = \"v # x\" ; c\n",
	"[a]\nk = \"a\\tb\\nc\\bd\\\"e\\\\f\"\n",
	"[a]\nk = one \\\n  two\n",
	"[a]\nk = one\\\n\n",
	"[a]\nk = # c \\\nnext = 1\n",
	"[a]\r\nk = v\r\nj = x\\\r\ny\r\n",
	"[a]\nk = v\rw\n",
	"[a]\nk = v\r\n",
	"[a]\nk = \"  p  \"\n",
	"[a]\nk = a    b\n",
	"[a]\nk = a\t\tb\n",
	"[a]\nk = a   \n",
	"[a]\nk = \"a\" \"b\"\n",
	"[a]\nk = a \"\" b\n",
	"[a]\nk = a \"\"  \n",
	"[a]\nk = \"\" x\n",
	"[a]\nk = \"  x  \"  y\n",
	"[a]\nk = x \\\n  y\n",
	"[a]\nk = x\t# c\n",
	"[ \"x\"]\nk=1\n",
	"[a \t \"x\"]\nk=1\n",
	"[a]\nk\n\t= 1\n",
	"[a] k = 1\n",
	"\xef\xbb\xbf[a]\nk=1\n",
	"\xef\xbb\xbf[a]\nk = v\n",
	"[a]\nk = v",
	"[a]\nk = v\\",
	"[a]\nk",
	"[a]\nk ",
	"[a]\nk # c\n",
	"[a]\nk ; c\n",
	"[a]\nk =\\\n",
	"[a]\nk\t=\tv\n",
	"[a]\nk=v=w\n",
	"[a]\n1k = v\n",
	"[a]\n-k = v\n",
	"[a]\nk_1 = v\n",
	"[a]\nk.b = v\n",
	"k = v\n",
	"[a\nk=v\n",
	"[a_b]\n",
	"[a b]\n",
	"[a \"b\n",
	"[a \"b\"x]\n",
	"[a \"b\" ]\n",
	"[a \"b\"\n]\n",
	"[a]\nk = \\q\n",
	"[a]\nk = \"v\n",
	"[a]\nk = \\0\n",
	"[a]\nk = \\x\n",
	"[a]\nk = 1\nk = 2\n",
	"[a]\n[a]\nk = 1\n",
	"[a]\n[a \"b\"]\nk = 1\n[a]\nj = 2\n",
	"[include]\npath = x\n[includeIf \"gitdir:/\"]\npath = y\n",
	"[extensions]\nobjectFormat = sha256\nnoop\n",
	"=\n",
	"[a]\n=v\n",
	"[a]\n\x0bk = v\n",
	"[a]\n\x0ck = v\n",
	"[a] \n\n\n k = v \n",
	"[a]\nk = \"\\\n\"\n",
	"[a]\nk = \"a\\\nb\"\n",
	"[a]\nk = \\\r\nb\n",
	"[a]\n\xc3\xa9 = v\n",
	"[a]\nk = \xc3\xa9\n",
	"[\xc3\xa9]\nk = v\n",
	"[a \"\xc3\xa9\"]\nk = v\n",
	"[a.b \"c\"]\nk=1\n",
	"[a.B \"c\"]\nk=1\n",
	"[a.b.c \"d\"]\nk=1\n",
	"[a.b \"c.d\"]\nk=1\n",
	"[a\r\"c\"]\nk=1\n",
	"[a\v\"c\"]\nk=1\n",
	"[a\f\"c\"]\nk=1\n",
	"[a \r \"c\"]\nk=1\n",
	"[a\r\n\"c\"]\nk=1\n",
	"[a. \"c\"]\nk=1\n",
	"[.a \"c\"]\nk=1\n",
	"[a\r]\nk=1\n",
	"[extensions \"x\"]\nbogus = 1\n",
	"[extensions.x]\nbogus = 1\n",
	"[core]\nworktree = /srv/x \\\n",
	"[core]\nworktree = /srv/x \\",
	"[core]\nworktree = /srv/x \\\n#c\n",
	"[core]\nworktree = /srv/x \\\n \n",
	"[core]\nworktree =]\r\\\n",
	"[core]\nworktree = a \\\n b \\\n",
	"[extensions]\nobjectformat = sha1 \\\n",
	"[core]\nbare = true \\\n",
	"[extensions \"\"]\nobjectformat = sha256\n",
}

func TestOracleInputs(t *testing.T) {
	needGit(t)
	for _, in := range oracleInputs {
		compareWithGit(t, []byte(in))
	}
}

// corpusFiles returns the committed fuzz corpus (testdata/fuzz/FuzzParse).
func corpusFiles(t testing.TB) map[string][]byte {
	t.Helper()
	dir := filepath.Join("testdata", "fuzz", "FuzzParse")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("committed corpus missing: %v", err)
	}
	m := map[string][]byte{}
	for _, e := range ents {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 || lines[0] != "go test fuzz v1" || !strings.HasPrefix(lines[1], "[]byte(") || !strings.HasSuffix(lines[1], ")") {
			t.Fatalf("%s: not a one-[]byte corpus file", e.Name())
		}
		s, err := strconv.Unquote(lines[1][len("[]byte(") : len(lines[1])-1])
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		m[e.Name()] = []byte(s)
	}
	return m
}

func TestOracleCorpus(t *testing.T) {
	needGit(t)
	files := corpusFiles(t)
	if len(files) < len(oracleInputs) {
		t.Fatalf("corpus has %d files, want at least %d", len(files), len(oracleInputs))
	}
	for _, data := range files {
		compareWithGit(t, data)
	}
}

// TestWriteCorpus regenerates the committed seed corpus from oracleInputs.
func TestWriteCorpus(t *testing.T) {
	if os.Getenv("GITCONFIG_WRITE_CORPUS") != "1" {
		t.Skip("set GITCONFIG_WRITE_CORPUS=1 to regenerate testdata/fuzz/FuzzParse")
	}
	dir := filepath.Join("testdata", "fuzz", "FuzzParse")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, in := range oracleInputs {
		body := "go test fuzz v1\n[]byte(" + strconv.Quote(in) + ")\n"
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("seed-%03d", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOracleTypedValues(t *testing.T) {
	needGit(t)
	vals := []string{
		"true", "TRUE", "Yes", "on", "1", "2", "false", "No", "OFF", "0", "", "010", "0x0", "0x10", "1k", "2147483647",
		"2147483648", "-2147483648", "-2147483649", "maybe", "tru", " true", " 5", "5 ", "+7", "-1", "-1k", "1K",
		"2m", "3G", "1t", "1kb", "k", "0x", "08", "abc", "-", "9223372036854775807", "-9223372036854775808",
		"9223372036854775808", "-9223372036854775809", "99999999999999999999999", "18446744073709551616", "9223372036854775807k",
		"8388608g", "8589934592g", "-8589934592g", "4294967296", "0x7fffffff", "0x80000000", "0xffffffffffffffff",
		"0x8000000000000000k", "1 k", "1_000", "٣",
	}
	for _, v := range vals {
		data := []byte("[a]\nk = \"" + v + "\"\n")
		p := writeFile(t, data)
		cfg, err := ParseBytes(data, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		bo, bok := runGit(t, "config", "--file", p, "--type=bool", "--get", "a.k")
		bv, _, berr := cfg.Bool("a.k")
		if bok != (berr == nil) || bok && strings.TrimSpace(string(bo)) != strconv.FormatBool(bv) {
			t.Errorf("bool %q: git %q ok=%v; ours %v err=%v", v, bo, bok, bv, berr)
		}
		io, iok := runGit(t, "config", "--file", p, "--type=int", "--get", "a.k")
		iv, _, ierr := cfg.Int("a.k")
		if iok != (ierr == nil) || iok && strings.TrimSpace(string(io)) != strconv.FormatInt(iv, 10) {
			t.Errorf("int %q: git %q ok=%v; ours %d err=%v", v, io, iok, iv, ierr)
		}
	}
	// A bare name: bool true, int refused.
	p := writeFile(t, []byte("[a]\nk\n"))
	bo, bok := runGit(t, "config", "--file", p, "--type=bool", "--get", "a.k")
	if !bok || strings.TrimSpace(string(bo)) != "true" {
		t.Errorf("git bare bool: %q %v", bo, bok)
	}
	if _, iok := runGit(t, "config", "--file", p, "--type=int", "--get", "a.k"); iok {
		t.Error("git accepts a bare name as an int")
	}
}

// TestOracleDiscovery: the strict readers and Section refuse exactly the
// repository configs that git's own repository setup refuses.
func TestOracleDiscovery(t *testing.T) {
	needGit(t)
	known := map[string]bool{"noop": true, "objectformat": true}
	cases := []string{
		"[core]\nrepositoryformatversion = 0\n",
		"[core]\nrepositoryformatversion = x\nrepositoryformatversion = 0\n",
		"[core]\nrepositoryformatversion = 2147483648\nrepositoryformatversion = 0\n",
		"[core]\nrepositoryformatversion = 0\nrepositoryformatversion = x\n",
		"[core]\nrepositoryformatversion = 0\nbare = maybe\nbare = true\n",
		"[core]\nrepositoryformatversion = 0\nbare = true\nbare = maybe\n",
		"[core]\nrepositoryformatversion = 0\nbare\n",
		"[core]\nrepositoryformatversion = 0\nworktree\n",
		"[core]\nrepositoryformatversion = 0\nworktree\nworktree = /x\n",
		"[core]\nrepositoryformatversion = 0\nworktree = /x\nworktree\n",
		"[core]\nrepositoryformatversion = 1\n[extensions]\nnoop = 1\n",
		"[core]\nrepositoryformatversion = 1\n[extensions]\nbogus = 1\n",
		"[core]\nrepositoryformatversion = 1\n[extensions \"x\"]\nbogus = 1\n",
		"[core]\nrepositoryformatversion = 1\n[extensions.x]\nbogus = 1\n",
		"[core]\nrepositoryformatversion = 1\n[Extensions \"x\"]\nnoop = 1\n",
		"[core]\nrepositoryformatversion = 1\n[extensions \"\"]\nobjectformat = sha256\n",
		"[core]\nrepositoryformatversion = 0\nbare = true \\\n",
		"[core]\nrepositoryformatversion = 0\nbare = true \\",
		"[core]\nrepositoryformatversion = 0 \\\n",
	}
	for _, in := range cases {
		dir := filepath.Join(t.TempDir(), "r.git")
		if _, ok := runGit(t, "init", "--bare", dir); !ok {
			t.Fatal("git init failed")
		}
		if err := os.WriteFile(filepath.Join(dir, "config"), []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		_, gitOK := runGit(t, "--git-dir="+dir, "rev-parse", "--is-bare-repository")
		cfg, err := ParseBytes([]byte(in), Limits{})
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		_, _, e1 := cfg.StrictBool("core.bare")
		ver, _, e2 := cfg.StrictInt32("core.repositoryformatversion")
		_, _, e3 := cfg.String("core.worktree")
		refuse := e1 != nil || e2 != nil || e3 != nil
		if !refuse && ver >= 1 {
			for _, e := range cfg.Section("extensions") {
				refuse = refuse || !known[strings.ToLower(e.Key)] || e.HasSubsection
			}
		}
		if gitOK == refuse {
			t.Errorf("%q: git accepts=%v, we refuse=%v (%v %v %v)", in, gitOK, refuse, e1, e2, e3)
		}
	}
}

func TestOracleLookupCase(t *testing.T) {
	needGit(t)
	data := []byte("[Core]\nBare = true\n[remote \"Origin\"]\nURL = u\n[a \"x.y\"]\nk = 1\n")
	p := writeFile(t, data)
	cfg, err := ParseBytes(data, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"core.bare", "CORE.bare", "remote.Origin.url", "remote.origin.url", "REMOTE.Origin.URL", "remote.url", "a.x.y.k", "a.k"} {
		out, ok := runGit(t, "config", "--file", p, "--get", n)
		v, set := cfg.Get(n)
		if ok != set || ok && strings.TrimSuffix(string(out), "\n") != v {
			t.Errorf("%s: git %q ok=%v; ours %q set=%v", n, out, ok, v, set)
		}
	}
}
