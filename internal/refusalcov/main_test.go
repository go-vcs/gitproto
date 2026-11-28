package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, profile string) (dir, prof string) {
	t.Helper()
	dir = t.TempDir()
	src := "package p\n\nfunc f(x int) error {\n\tif x > 0 {\n\t\treturn corrupt(\"a\")\n\t}\n\tif x < 0 {\n\t\treturn nil\n\t}\n\treturn limitErr(\"b\")\n}\n"
	if err := os.MkdirAll(filepath.Join(dir, "packfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "packfile", "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	prof = filepath.Join(dir, "c.out")
	if err := os.WriteFile(prof, []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, prof
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := RootCmd()
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestMissedAndHit(t *testing.T) {
	// Block 1 (corrupt) hit, block 2 (return nil) never run and not a refusal,
	// block 3 (limitErr) never run.
	dir, prof := fixture(t, "mode: set\nm/packfile/p.go:4.10,6.3 1 1\nm/packfile/p.go:7.10,9.3 1 0\nm/packfile/p.go:10.2,10.20 1 0\nm/other/q.go:1.1,2.1 1 0\n")
	out, err := run(t, "--module", "m", "--dir", dir, prof)
	if err == nil {
		t.Fatal("a missed refusal must be an error")
	}
	for _, want := range []string{"MISSED packfile/p.go:10:", "refusal blocks: 2, executed: 1, never executed: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "p.go:7") || strings.Contains(out, "q.go") {
		t.Errorf("a non-refusal or another package was reported:\n%s", out)
	}
}

func TestAllHit(t *testing.T) {
	dir, prof := fixture(t, "mode: set\nm/packfile/p.go:4.10,6.3 1 3\nm/packfile/p.go:10.2,10.20 1 1\n")
	out, err := run(t, "--module", "m", "--dir", dir, prof)
	if err != nil || !strings.Contains(out, "never executed: 0") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestBadProfiles(t *testing.T) {
	// Each is refused for its own reason, named in the error.
	for _, c := range []struct{ profile, want string }{
		{"mode: set\n", "holds no block"},
		{"mode: set\nnonsense\n", "malformed profile line"},
		{"mode: set\nm/packfile/p.go:4.1,6.3 1\n", "malformed profile line"},
		{"mode: set\nm/packfile/p.go:4.1 1 1\n", "malformed profile line"},
		{"mode: set\nm/packfile/p.go:x.1,6.3 1 1\n", "malformed profile line"},
		{"mode: set\nm/packfile/p.go:4.1,y.3 1 1\n", "malformed profile line"},
		{"mode: set\nm/packfile/p.go:4.1,6.3 1 z\n", "malformed profile line"},
		{"mode: set\nm/packfile/p.go:99.1,100.3 1 1\n", "outside the file"},
		{"mode: set\nm/packfile/p.go:0.1,2.3 1 1\n", "outside the file"},
		{"mode: set\nm/packfile/gone.go:1.1,2.3 1 1\n", "no such file"},
		{"mode: set\n" + strings.Repeat("x", 100000) + "\n", "too long"},
	} {
		dir, prof := fixture(t, c.profile)
		_, err := run(t, "--module", "m", "--dir", dir, prof)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%.40q: got %v, want %q", c.profile, err, c.want)
		}
	}
	if _, err := run(t, "--module", "m", "/nonexistent/profile"); err == nil || !strings.Contains(err.Error(), "/nonexistent/profile") {
		t.Errorf("a missing profile: %v", err)
	}
	if _, err := run(t); err == nil {
		t.Error("accepted no argument")
	}
}

func TestMainExits(t *testing.T) {
	var code int
	osExit = func(c int) { code = c }
	defer func() { osExit = os.Exit }()
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"refusalcov"}
	main()
	if code != 1 {
		t.Errorf("exit code %d", code)
	}
}
