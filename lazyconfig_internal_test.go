package gitproto

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func writeCfg(t *testing.T, dir, text string) string {
	t.Helper()
	p := filepath.Join(dir, "config")
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantRefused(t *testing.T, err error, target error) {
	t.Helper()
	var ce *ConfigError
	if !errors.Is(err, ErrConfigRefused) || !errors.As(err, &ce) {
		t.Fatalf("err = %v, want a *ConfigError matching ErrConfigRefused", err)
	}
	if target != nil && !errors.Is(err, target) {
		t.Errorf("err = %v, does not wrap %v", err, target)
	}
}

// What is not known to be safe is refused: a config over the bound, one that is
// not a regular file, and one whose read fails.
func TestScanConfigFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := scanConfig(filepath.Join(dir, "config")); err != nil {
		t.Fatalf("missing config: %v, want it skipped", err)
	}
	p := writeCfg(t, dir, "# "+string(make([]byte, 100))+"\n")

	old := maxScanConfigBytes
	maxScanConfigBytes = 50
	err := scanConfig(p)
	maxScanConfigBytes = old
	wantRefused(t, err, errTooLarge)

	// A file that grows after the size check is caught by the read bound.
	small := writeCfg(t, t.TempDir(), "# x\n")
	maxScanConfigBytes = 50
	oldRead := readAllFn
	readAllFn = func(io.Reader) ([]byte, error) { return make([]byte, 51), nil }
	err = scanConfig(small)
	maxScanConfigBytes = old
	readAllFn = oldRead
	wantRefused(t, err, errTooLarge)

	// A directory is not a regular file.
	d := filepath.Join(dir, "d")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, scanConfig(d), nil)

	// A read failure.
	boom := errors.New("boom")
	readAllFn = func(io.Reader) ([]byte, error) { return nil, boom }
	err = scanConfig(small)
	readAllFn = oldRead
	wantRefused(t, err, boom)
}

// An unreadable commondir is a refusal, not a silent fall back to Dir.
func TestCheckConfigRefusesABadCommonDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte("nowhere-at-all\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, (&GitRepo{Dir: dir}).checkConfig(), nil)
}

// A configuration the parser cannot read is refused, not skipped.
func TestScanConfigRefusesAnUnparsableFile(t *testing.T) {
	p := writeCfg(t, t.TempDir(), "[broken\n")
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("scanConfig panicked: %v", r)
		}
	}()
	wantRefused(t, scanConfig(p), nil)
}

// core.commitGraph=false in the repository's config turns the commit-graph off
// (git does not read it then); the last value wins, across config and
// config.worktree; fetch.writeCommitGraph does not matter; a value that is not a
// boolean turns it off, never on.
func TestCommitGraphDisabled(t *testing.T) {
	cases := []struct {
		name, cfg, wt string
		want          bool
	}{
		{"unset", "[core]\n\tbare = true\n", "", false},
		{"false", "[core]\n\tcommitGraph = false\n", "", true},
		{"no", "[core]\n\tCOMMITGRAPH = No\n", "", true},
		{"zero", "[core]\n\tcommitgraph = 0\n", "", true},
		{"true", "[core]\n\tcommitGraph = true\n", "", false},
		{"bare name is true", "[core]\n\tcommitGraph\n", "", false},
		{"last wins, on", "[core]\n\tcommitGraph = false\n\tcommitGraph = true\n", "", false},
		{"last wins, off", "[core]\n\tcommitGraph = true\n\tcommitGraph = off\n", "", true},
		{"worktree turns it off", "[core]\n\tcommitGraph = true\n", "[core]\n\tcommitGraph = false\n", true},
		{"worktree turns it on", "[core]\n\tcommitGraph = false\n", "[core]\n\tcommitGraph = true\n", false},
		{"not a boolean", "[core]\n\tcommitGraph = maybe\n", "", true},
		{"fetch.writeCommitGraph is not read", "[fetch]\n\twriteCommitGraph = false\n", "", false},
		{"another section", "[gc]\n\tcommitGraph = false\n", "", false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		writeCfg(t, dir, c.cfg)
		if c.wt != "" {
			if err := os.WriteFile(filepath.Join(dir, "config.worktree"), []byte(c.wt), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := (&GitRepo{Dir: dir}).commitGraphDisabled(); got != c.want {
			t.Errorf("%s: commitGraphDisabled = %v, want %v", c.name, got, c.want)
		}
	}
	// No config at all: the graph stays on.
	if (&GitRepo{Dir: t.TempDir()}).commitGraphDisabled() {
		t.Error("no config: commitGraphDisabled = true, want false")
	}
}

// run refuses before it starts git, and says so by assertion.
func TestRunReturnsTheConfigRefusal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[remote \"x\"]\n\tvcs = ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &GitRepo{Dir: dir}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("run panicked: %v", r)
			}
		}()
		out, err := g.run(context.Background(), "", "rev-parse", "HEAD")
		if out != nil {
			t.Errorf("out = %q, want nil", out)
		}
		wantRefused(t, err, nil)
	}()
}

func TestConfigErrorText(t *testing.T) {
	for _, c := range []struct {
		e    ConfigError
		want string
	}{
		{ConfigError{File: "f", Line: 3, Name: "remote.x.vcs", Reason: "r"}, "gitproto: refusing repository: f:3: r (remote.x.vcs)"},
		{ConfigError{File: "f", Reason: "r", Err: errors.New("e")}, "gitproto: refusing repository: f: r: e"},
		{ConfigError{File: "f", Reason: "r"}, "gitproto: refusing repository: f: r"},
	} {
		if got := c.e.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
}
