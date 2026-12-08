package repo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitIn runs the oracle with the ceiling at ceil and no global configuration.
func gitIn(t *testing.T, dir, ceil string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CEILING_DIRECTORIES=" + ceil,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}
	out, err := cmd.Output()
	// git for Windows prints C:/x; the paths we return use the OS separator.
	return filepath.FromSlash(strings.TrimSpace(string(out))), err
}

type gitView struct {
	ok                 bool
	gitDir, top        string
	bare, insideGitDir string
}

func oracleView(t *testing.T, start, ceil string) gitView {
	t.Helper()
	var v gitView
	var err error
	if v.gitDir, err = gitIn(t, start, ceil, "rev-parse", "--absolute-git-dir"); err != nil {
		return v
	}
	v.ok = true
	v.bare, _ = gitIn(t, start, ceil, "rev-parse", "--is-bare-repository")
	v.insideGitDir, _ = gitIn(t, start, ceil, "rev-parse", "--is-inside-git-dir")
	v.top, _ = gitIn(t, start, ceil, "rev-parse", "--show-toplevel")
	return v
}

func mkRepo(t *testing.T, dir string, args ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, append([]string{"init", "-q"}, args...)...)
}

func mkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func discoverOpts() Options { return Options{Bare: BareAll} }

// TestDiscoverAgainstGit compares Discover with `git rev-parse` on the same
// trees (git 2.x as the oracle, ceiling at the temp dir's parent).
func TestDiscoverAgainstGit(t *testing.T) {
	needGit(t)
	type row struct {
		name  string
		build func(t *testing.T, w string) string // returns start
		// wantErr, when not nil, is the kind both git (exit != 0) and we report.
		wantErr error
	}
	rows := []row{
		{name: "init, start deep", build: func(t *testing.T, w string) string {
			mkRepo(t, w)
			return mkdir(t, filepath.Join(w, "a", "b"))
		}},
		{name: "start is the work tree", build: func(t *testing.T, w string) string {
			mkRepo(t, w)
			return w
		}},
		{name: "start through a symlink", build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "r"))
			mkdir(t, filepath.Join(w, "r", "d"))
			if err := os.Symlink(filepath.Join(w, "r", "d"), filepath.Join(w, "ln")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(w, "ln")
		}},
		{name: "separate git dir (gitfile)", build: func(t *testing.T, w string) string {
			mkdir(t, filepath.Join(w, "wt"))
			mustGit(t, filepath.Join(w, "wt"), "init", "-q", "--separate-git-dir", filepath.Join(w, "gd"))
			return mkdir(t, filepath.Join(w, "wt", "x"))
		}},
		{name: "invalid .git directory is skipped", build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "r"))
			return mkdir(t, filepath.Join(w, "r", "sub", ".git"))
		}},
		{name: "gitfile to nowhere is fatal", wantErr: ErrNotRepository, build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "r"))
			write(t, filepath.Join(w, "r", "sub2", ".git"), "gitdir: ../nowhere\n")
			return filepath.Join(w, "r", "sub2")
		}},
		{name: "garbage gitfile is fatal", wantErr: ErrNotRepository, build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "r"))
			write(t, filepath.Join(w, "r", "sub3", ".git"), "garbage\n")
			return filepath.Join(w, "r", "sub3")
		}},
		{name: "inside .git", build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "r"))
			return filepath.Join(w, "r", ".git", "objects")
		}},
		{name: "bare repository", build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			return filepath.Join(w, "b.git")
		}},
		{name: "bare repository, start in its objects", build: func(t *testing.T, w string) string {
			mkRepo(t, filepath.Join(w, "b.git"), "--bare")
			return filepath.Join(w, "b.git", "objects")
		}},
		{name: "no repository", wantErr: ErrNotFound, build: func(t *testing.T, w string) string {
			return mkdir(t, filepath.Join(w, "empty", "x"))
		}},
	}
	for _, rw := range rows {
		t.Run(rw.name, func(t *testing.T) {
			w := real(t, t.TempDir())
			ceil := filepath.Dir(w)
			start := rw.build(t, w)
			want := oracleView(t, start, ceil)
			o := discoverOpts()
			o.Ceilings = []string{ceil}
			r, err := Discover(start, o)
			if rw.wantErr != nil {
				if want.ok && rw.wantErr != ErrNotFound {
					t.Fatalf("git accepted: %+v", want)
				}
				if want.ok && rw.wantErr == ErrNotFound {
					t.Fatalf("git found a repository: %+v", want)
				}
				if !errors.Is(err, rw.wantErr) {
					t.Fatalf("got %v, want kind %v", err, rw.wantErr)
				}
				return
			}
			if !want.ok {
				t.Fatalf("git refused, we accepted %+v", r)
			}
			if err != nil {
				t.Fatalf("git found %+v, we: %v", want, err)
			}
			defer r.Close()
			if r.GitDir != want.gitDir {
				t.Errorf("GitDir %s, git %s", r.GitDir, want.gitDir)
			}
			if got := boolStr(r.Bare); got != want.bare {
				t.Errorf("Bare %s, git %s", got, want.bare)
			}
			if got := boolStr(r.InsideGitDir); got != want.insideGitDir {
				t.Errorf("InsideGitDir %s, git %s", got, want.insideGitDir)
			}
			if r.WorkTree != want.top {
				t.Errorf("WorkTree %q, git toplevel %q", r.WorkTree, want.top)
			}
		})
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestDiscoverBarePolicy(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, filepath.Join(w, "b.git"), "--bare")
	o := Options{Ceilings: []string{filepath.Dir(w)}}
	if _, err := Discover(filepath.Join(w, "b.git", "refs"), o); !errors.Is(err, ErrBare) {
		t.Fatalf("BareExplicit: %v", err)
	}
	// An explicit path always accepts.
	o.GitDir = filepath.Join(w, "b.git")
	r, err := Discover(w, o)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	o.GitDir = ""
	o.Bare = BareAll
	r, err = Discover(filepath.Join(w, "b.git", "refs"), o)
	if err != nil || !r.Bare || !r.InsideGitDir {
		t.Fatalf("%+v %v", r, err)
	}
	r.Close()
}

func TestDiscoverCeilings(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, w)
	deep := mkdir(t, filepath.Join(w, "a", "b"))
	nf := func(t *testing.T, err error) *NotFoundError {
		t.Helper()
		var e *NotFoundError
		if !errors.As(err, &e) || !errors.Is(err, ErrNotFound) {
			t.Fatalf("not a NotFoundError: %v", err)
		}
		return e
	}
	t.Run("ceiling above start stops the climb", func(t *testing.T) {
		_, err := Discover(deep, Options{Ceilings: []string{filepath.Join(w, "a")}})
		e := nf(t, err)
		if e.Reason != ReasonCeiling || e.StoppedAt != deep || e.Start != deep {
			t.Fatalf("%+v", e)
		}
		if !strings.Contains(e.Error(), deep) {
			t.Fatal(e.Error())
		}
	})
	t.Run("ceiling equal to start does not exclude it", func(t *testing.T) {
		r, err := Discover(w, Options{Ceilings: []string{w}})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		if _, err := gitIn(t, w, w, "rev-parse", "--git-dir"); err != nil {
			t.Fatal("git disagrees:", err)
		}
	})
	t.Run("ceiling is the work tree", func(t *testing.T) {
		_, err := Discover(deep, Options{Ceilings: []string{w}})
		nf(t, err)
		if _, err := gitIn(t, deep, w, "rev-parse", "--git-dir"); err == nil {
			t.Fatal("git climbed into the ceiling")
		}
	})
	t.Run("symlinked ceiling", func(t *testing.T) {
		link := filepath.Join(filepath.Dir(w), filepath.Base(w)+"-ln")
		if err := os.Symlink(w, link); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(link)
		// Resolved: the link names w, which is the work tree: stops.
		_, err := Discover(deep, Options{Ceilings: []string{link}})
		nf(t, err)
		_, gerr := gitIn(t, deep, link, "rev-parse", "--git-dir")
		if gerr == nil {
			t.Fatal("git did not resolve the ceiling")
		}
		// An empty entry first keeps the later entries unresolved: the link
		// is not an ancestor of the physical start, so the climb goes on.
		dirs, resolved := ParseCeilings(string(os.PathListSeparator) + link)
		if !resolved || len(dirs) != 1 || dirs[0] != link {
			t.Fatalf("%v %v", dirs, resolved)
		}
		r, err := Discover(deep, Options{Ceilings: dirs, CeilingsResolved: resolved})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		if _, gerr := gitIn(t, deep, string(os.PathListSeparator)+link, "rev-parse", "--git-dir"); gerr != nil {
			t.Fatal("git disagrees on the empty entry:", gerr)
		}
	})
	t.Run("relative and missing entries are ignored", func(t *testing.T) {
		r, err := Discover(deep, Options{Ceilings: []string{"rel", filepath.Join(w, "missing"), ""}})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
	})
	t.Run("depth limit", func(t *testing.T) {
		_, err := Discover(deep, Options{Limits: Limits{MaxWalkDepth: 2}})
		if e := nf(t, err); e.Reason != ReasonDepthLimit || e.StoppedAt != filepath.Join(w, "a") {
			t.Fatalf("%+v", e)
		}
		r, err := Discover(deep, Options{Limits: Limits{MaxWalkDepth: 3}})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
	})
	t.Run("root", func(t *testing.T) {
		defer func(old func(string) (uint64, bool, error)) { sys.devOf = old }(sys.devOf)
		sys.devOf = func(string) (uint64, bool, error) { return 1, true, nil }
		e := mkdir(t, filepath.Join(t.TempDir(), "x"))
		_, err := Discover(e, Options{Confine: filepath.Dir(e)})
		if x := nf(t, err); x.Reason != ReasonCeiling {
			t.Fatalf("%+v", x)
		}
	})
}

func TestDiscoverFilesystemBoundary(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, w)
	deep := mkdir(t, filepath.Join(w, "a"))
	defer func(old func(string) (uint64, bool, error)) { sys.devOf = old }(sys.devOf)
	sys.devOf = func(p string) (uint64, bool, error) {
		if p == deep {
			return 2, true, nil
		}
		return 1, true, nil
	}
	_, err := Discover(deep, Options{})
	var e *NotFoundError
	if !errors.As(err, &e) || e.Reason != ReasonFilesystemBoundary || e.StoppedAt != deep {
		t.Fatalf("%v", err)
	}
	r, err := Discover(deep, Options{AcrossFilesystems: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	// No st_dev on the system: no boundary.
	sys.devOf = func(string) (uint64, bool, error) { return 0, false, nil }
	r, err = Discover(deep, Options{})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	sys.devOf = func(p string) (uint64, bool, error) { return 0, false, errors.New("boom") }
	if _, err := Discover(deep, Options{}); !errors.Is(err, ErrNotRepository) {
		t.Fatal(err)
	}
	sys.devOf = func(p string) (uint64, bool, error) {
		if p == deep {
			return 1, true, nil
		}
		return 0, true, errors.New("boom")
	}
	if _, err := Discover(deep, Options{}); !errors.Is(err, ErrNotRepository) {
		t.Fatal(err)
	}
}

func TestDiscoverHostile(t *testing.T) {
	needGit(t)
	t.Run("FIFO named .git does not block", func(t *testing.T) {
		w := real(t, t.TempDir())
		mkRepo(t, w)
		sub := mkdir(t, filepath.Join(w, "s"))
		if err := mkfifo(filepath.Join(sub, ".git")); err != nil {
			t.Skip(err)
		}
		done := make(chan error, 1)
		go func() { _, err := Discover(sub, Options{}); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrNotRepository) {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Discover blocked on a FIFO")
		}
	})
	t.Run("start missing or a file", func(t *testing.T) {
		w := real(t, t.TempDir())
		if _, err := Discover(filepath.Join(w, "nope"), Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
		write(t, filepath.Join(w, "f"), "x")
		if _, err := Discover(filepath.Join(w, "f"), Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
		if _, err := Discover("", Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
	t.Run("Confine", func(t *testing.T) {
		w := real(t, t.TempDir())
		mkRepo(t, filepath.Join(w, "r"))
		inside := mkdir(t, filepath.Join(w, "r", "d"))
		if _, err := Discover(inside, Options{Confine: filepath.Join(w, "other")}); !errors.Is(err, ErrConfined) {
			t.Fatal(err)
		}
		mkdir(t, filepath.Join(w, "other"))
		if _, err := Discover(inside, Options{Confine: filepath.Join(w, "other")}); !errors.Is(err, ErrConfined) {
			t.Fatal(err)
		}
		// The repository is above Confine: not reached.
		if _, err := Discover(inside, Options{Confine: inside}); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		r, err := Discover(inside, Options{Confine: filepath.Join(w, "r")})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		if _, err := Discover(inside, Options{Confine: filepath.Join(w, "missing")}); !errors.Is(err, ErrConfined) {
			t.Fatal(err)
		}
	})
	t.Run("NoHops", func(t *testing.T) {
		w := real(t, t.TempDir())
		mkRepo(t, filepath.Join(w, "r"))
		inside := mkdir(t, filepath.Join(w, "r", "d"))
		r, err := Discover(inside, Options{NoHops: true})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		ln := filepath.Join(w, "ln")
		if err := os.Symlink(inside, ln); err != nil {
			t.Fatal(err)
		}
		if _, err := Discover(ln, Options{NoHops: true}); !errors.Is(err, ErrUnsupported) {
			t.Fatal(err)
		}
		// A gitfile is not followed.
		mkdir(t, filepath.Join(w, "g"))
		mustGit(t, filepath.Join(w, "g"), "init", "-q", "--separate-git-dir", filepath.Join(w, "gd"))
		if _, err := Discover(filepath.Join(w, "g"), Options{NoHops: true}); !errors.Is(err, ErrUnsupported) {
			t.Fatal(err)
		}
	})
	t.Run("an unsafe owner is fatal, not a reason to climb", func(t *testing.T) {
		w := real(t, t.TempDir())
		mkRepo(t, w)
		sub := mkdir(t, filepath.Join(w, "s"))
		plat := hostPlatform()
		plat.owner = func(*os.File, os.FileInfo) (string, error) { return "99999", nil }
		if _, err := discover(sub, Options{}, plat); !errors.Is(err, ErrUnsafe) {
			t.Fatal(err)
		}
	})
}

func TestDiscoverExplicitGitDir(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, filepath.Join(w, "r"))
	cwd := mkdir(t, filepath.Join(w, "elsewhere"))
	r, err := Discover(cwd, Options{GitDir: filepath.Join(w, "r", ".git")})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.WorkTree != cwd || r.InsideGitDir || r.Bare {
		t.Fatalf("%+v", r)
	}
	// No start: no work tree.
	r2, err := Discover("", Options{GitDir: filepath.Join(w, "r", ".git")})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if r2.WorkTree != "" {
		t.Fatalf("%+v", r2)
	}
	// An explicit WorkTree wins.
	r3, err := Discover(cwd, Options{GitDir: filepath.Join(w, "r", ".git"), WorkTree: filepath.Join(w, "r")})
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Close()
	if r3.WorkTree != filepath.Join(w, "r") {
		t.Fatalf("%+v", r3)
	}
	if _, err := Discover(cwd, Options{GitDir: filepath.Join(w, "nope")}); !errors.Is(err, ErrNotRepository) {
		t.Fatal(err)
	}
}

func TestOptionsFromEnvAndCeilings(t *testing.T) {
	env := map[string]string{
		"GIT_DIR": "/g", "GIT_WORK_TREE": "/w", "GIT_COMMON_DIR": "/c", "GIT_OBJECT_DIRECTORY": "/o",
		"GIT_CEILING_DIRECTORIES":         "/x" + string(os.PathListSeparator) + "rel" + string(os.PathListSeparator) + "/y",
		"GIT_DISCOVERY_ACROSS_FILESYSTEM": "yes",
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	o, err := OptionsFromEnv(lookup)
	if err != nil {
		t.Fatal(err)
	}
	if o.GitDir != "/g" || o.WorkTree != "/w" || o.CommonDir != "/c" || o.ObjectsDir != "/o" || !o.AcrossFilesystems || o.CeilingsResolved {
		t.Fatalf("%+v", o)
	}
	want := []string{"/x", "/y"}
	if isWindows { // a rooted entry gets the current drive, as in git
		for i, w := range want {
			a, err := filepath.Abs(w)
			if err != nil {
				t.Fatal(err)
			}
			want[i] = a
		}
	}
	if len(o.Ceilings) != 2 || o.Ceilings[0] != want[0] || o.Ceilings[1] != want[1] {
		t.Fatalf("%v, want %v", o.Ceilings, want)
	}
	if o, err = OptionsFromEnv(func(string) (string, bool) { return "", false }); err != nil || o.GitDir != "" || o.Ceilings != nil || o.AcrossFilesystems {
		t.Fatalf("%+v %v", o, err)
	}
	for _, c := range []struct{ k, v string }{
		{"GIT_ALTERNATE_OBJECT_DIRECTORIES", "/a"},
		{"GIT_DISCOVERY_ACROSS_FILESYSTEM", "maybe"},
	} {
		if _, err := OptionsFromEnv(func(k string) (string, bool) {
			if k == c.k {
				return c.v, true
			}
			return "", false
		}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s: %v", c.k, err)
		}
	}
	for v, want := range map[string]bool{"true": true, "ON": true, "1": true, "2": true, "false": false, "No": false, "off": false, "0": false} {
		o, err := OptionsFromEnv(func(k string) (string, bool) {
			if k == "GIT_DISCOVERY_ACROSS_FILESYSTEM" {
				return v, true
			}
			return "", false
		})
		if err != nil || o.AcrossFilesystems != want {
			t.Fatalf("%q: %v %v", v, o.AcrossFilesystems, err)
		}
	}
	if d, r := ParseCeilings(""); d != nil || r {
		t.Fatal(d, r)
	}
	sep := string(os.PathListSeparator)
	d, r := ParseCeilings("/nonexistent-zz" + sep + sep + "/after")
	after := "/after"
	if isWindows { // anchored to the current drive, as above
		if after, err = filepath.Abs(after); err != nil {
			t.Fatal(err)
		}
	}
	if !r || len(d) != 1 || d[0] != after {
		t.Fatalf("%v %v, want %q", d, r, after)
	}
}

func TestNotFoundErrorIs(t *testing.T) {
	var err error = &NotFoundError{Start: "/s", StoppedAt: "/t", Reason: ReasonRoot}
	if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrBare) {
		t.Fatal("kind")
	}
	if got := err.Error(); got != "repo: no git repository found: from /s, stopped at /t (root)" {
		t.Fatal(got)
	}
}

func TestDiscoverDefaultsAndWorkTreeConfig(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, w)
	if (Limits{}).withDefaults().MaxWalkDepth != 4096 {
		t.Fatal("default depth")
	}
	// core.bare=true in .git: bare, but reached through `.git`, which
	// safe.bareRepository=explicit accepts.
	mustGit(t, w, "config", "core.bare", "true")
	if r, err := Discover(w, Options{}); err != nil || !r.Bare {
		t.Fatal(err)
	} else {
		r.Close()
	}
	want := oracleView(t, w, filepath.Dir(w))
	r, err := Discover(w, Options{Bare: BareAll})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if boolStr(r.Bare) != want.bare || r.WorkTree != want.top {
		t.Fatalf("%+v vs git %+v", r, want)
	}
}

// TestDiscoverBenchVersusGit times Discover against `git rev-parse
// --absolute-git-dir` (a process per call, so Discover must not be slower).
func TestDiscoverBenchVersusGit(t *testing.T) {
	needGit(t)
	w := real(t, t.TempDir())
	mkRepo(t, w)
	deep := mkdir(t, filepath.Join(w, "a", "b", "c", "d"))
	o := Options{Ceilings: []string{filepath.Dir(w)}}
	const n = 20
	t0 := time.Now()
	for i := 0; i < n; i++ {
		r, err := Discover(deep, o)
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
	}
	ours := time.Since(t0) / n
	t0 = time.Now()
	for i := 0; i < n; i++ {
		if _, err := gitIn(t, deep, filepath.Dir(w), "rev-parse", "--absolute-git-dir"); err != nil {
			t.Fatal(err)
		}
	}
	theirs := time.Since(t0) / n
	t.Logf("Discover %v, git rev-parse %v", ours, theirs)
	if ours > theirs {
		t.Errorf("Discover (%v) slower than git (%v)", ours, theirs)
	}
}
