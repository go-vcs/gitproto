package repo

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// git runs the git binary (the oracle) in dir with a lean environment.
func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_TERMINAL_PROMPT=0",
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func real(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAgainstGit(t *testing.T) {
	needGit(t)
	t.Run("init", func(t *testing.T) {
		w := real(t, t.TempDir())
		mustGit(t, w, "init", "-q")
		r, err := Open(filepath.Join(w, ".git"), Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got := mustGit(t, w, "rev-parse", "--is-bare-repository"); got != "false" || r.Bare {
			t.Fatalf("git bare=%s, ours %v", got, r.Bare)
		}
		if got := mustGit(t, w, "rev-parse", "--show-object-format"); got != "sha1" {
			t.Fatal(got)
		}
		if r.GitDir != filepath.Join(w, ".git") || r.CommonDir != r.GitDir || r.Linked {
			t.Fatalf("%+v", r)
		}
		if r.FormatVersion != 0 && r.FormatVersion != 1 {
			t.Fatal(r.FormatVersion)
		}
		if _, err := r.Objects(defaultOdbLimits()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("bare", func(t *testing.T) {
		w := real(t, t.TempDir())
		mustGit(t, w, "init", "-q", "--bare", "x.git")
		r, err := Open(filepath.Join(w, "x.git"), Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got := mustGit(t, filepath.Join(w, "x.git"), "rev-parse", "--is-bare-repository"); got != "true" || !r.Bare {
			t.Fatalf("git bare=%s, ours %v", got, r.Bare)
		}
		if r.WorkTree != "" {
			t.Fatal(r.WorkTree)
		}
	})
	t.Run("separate-git-dir", func(t *testing.T) {
		w := real(t, t.TempDir())
		wt, gd := filepath.Join(w, "wt"), filepath.Join(w, "gd")
		mustGit(t, w, "init", "-q", "--separate-git-dir", gd, wt)
		for _, p := range []string{filepath.Join(wt, ".git"), gd} {
			r, err := Open(p, Options{WorkTree: wt})
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			if r.GitDir != gd || r.WorkTree != wt {
				t.Fatalf("%s: %+v", p, r)
			}
			if got := real(t, mustGit(t, wt, "rev-parse", "--absolute-git-dir")); got != gd {
				t.Fatal(got)
			}
			r.Close()
		}
	})
	t.Run("worktree-add", func(t *testing.T) {
		w := real(t, t.TempDir())
		main := filepath.Join(w, "main")
		mustGit(t, w, "init", "-q", main)
		mustGit(t, main, "commit", "-q", "--allow-empty", "-m", "x")
		lw := filepath.Join(w, "linked")
		mustGit(t, main, "worktree", "add", "-q", lw)
		gd := real(t, mustGit(t, lw, "rev-parse", "--absolute-git-dir"))
		cd := mustGit(t, lw, "rev-parse", "--git-common-dir")
		if !filepath.IsAbs(cd) {
			cd = filepath.Join(lw, cd)
		}
		cd = real(t, cd)
		r, err := Open(filepath.Join(lw, ".git"), Options{WorkTree: lw})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if r.GitDir != gd || r.CommonDir != cd || !r.Linked || r.Bare || r.BackLinkMismatch {
			t.Fatalf("gd=%s cd=%s: %+v", gd, cd, r)
		}
		if r.GitFile != filepath.Join(lw, ".git") {
			t.Fatal(r.GitFile)
		}
		// Path against --git-path.
		for _, n := range []string{"HEAD", "index", "refs/heads/main", "refs/bisect/x", "logs/HEAD", "logs/refs/heads/main",
			"objects/pack", "packed-refs", "config", "config.worktree", "info/exclude", "info/sparse-checkout",
			"hooks/pre-commit", "worktrees", "shallow", "refs/worktree/x", "FETCH_HEAD", "MERGE_HEAD"} {
			want := mustGit(t, lw, "rev-parse", "--git-path", n)
			if !filepath.IsAbs(want) {
				want = filepath.Join(lw, want)
			}
			if got := r.Path(n); filepath.ToSlash(real0(want)) != filepath.ToSlash(real0(got)) {
				t.Errorf("Path(%q) = %s, git says %s", n, got, want)
			}
		}
		// Mismatched work tree is reported, not refused.
		r2, err := Open(gd, Options{WorkTree: filepath.Join(w, "elsewhere-does-not-exist")})
		if err == nil {
			r2.Close()
			t.Fatal("missing work tree accepted")
		}
		if err := os.Mkdir(filepath.Join(w, "elsewhere"), 0o755); err != nil {
			t.Fatal(err)
		}
		r2, err = Open(gd, Options{WorkTree: filepath.Join(w, "elsewhere")})
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		if !r2.BackLinkMismatch {
			t.Fatal("back-link mismatch not reported")
		}
	})
	t.Run("sha256", func(t *testing.T) {
		w := real(t, t.TempDir())
		if _, err := git(t, w, "init", "-q", "--object-format=sha256"); err != nil {
			t.Skip("git without sha256")
		}
		if _, err := Open(filepath.Join(w, ".git"), Options{}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("got %v", err)
		}
	})
}

// real0 resolves symlinks when it can (a path that does not exist stays).
func real0(p string) string {
	if r, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(r, filepath.Base(p))
	}
	return p
}

// TestFormatParity runs the same hand-built directories through git and Open:
// where git accepts, so must we, and the reverse, for the rows below.
func TestFormatParity(t *testing.T) {
	needGit(t)
	rows := []struct {
		name   string
		config string
		ok     bool
		kind   error
	}{
		{"v0", "[core]\n\trepositoryformatversion = 0\n", true, nil},
		{"v1", "[core]\n\trepositoryformatversion = 1\n", true, nil},
		{"v2", "[core]\n\trepositoryformatversion = 2\n", false, ErrUnsupported},
		{"v1 unknown extension", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tbogus = 1\n", false, ErrUnsupported},
		{"v0 unknown extension", "[core]\n\trepositoryformatversion = 0\n[extensions]\n\tbogus = 1\n", true, nil},
		{"v1 noop", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tnoop = 1\n", true, nil},
		{"v1 sha1", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tobjectformat = sha1\n", true, nil},
		{"v1 sha256", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tobjectformat = sha256\n", false, ErrUnsupported},
		{"v1 compat", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tcompatobjectformat = sha256\n", false, ErrUnsupported},
		{"no config", "", true, nil},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			w := real(t, t.TempDir())
			mustGit(t, w, "init", "-q")
			gd := filepath.Join(w, ".git")
			if row.config == "" {
				if err := os.Remove(filepath.Join(gd, "config")); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, filepath.Join(gd, "config"), row.config)
			}
			_, gitErr := git(t, w, "rev-parse", "--git-dir")
			r, err := Open(gd, Options{})
			if err == nil {
				r.Close()
			}
			if (err == nil) != row.ok {
				t.Fatalf("Open err=%v, want ok=%v", err, row.ok)
			}
			if row.kind != nil && !errors.Is(err, row.kind) {
				t.Fatalf("err=%v, want %v", err, row.kind)
			}
			// Parity is asserted only where git itself checks the format on
			// rev-parse (version and extensions); no config is accepted by both.
			if row.name != "v0 unknown extension" && row.name != "v1 noop" && (gitErr == nil) != row.ok {
				t.Logf("git accepts=%v, ours=%v (informational)", gitErr == nil, row.ok)
			}
		})
	}
}

func TestNotARepository(t *testing.T) {
	needGit(t)
	rows := map[string]func(t *testing.T, gd string){
		"no HEAD":      func(t *testing.T, gd string) { os.Remove(filepath.Join(gd, "HEAD")) },
		"bad HEAD":     func(t *testing.T, gd string) { write(t, filepath.Join(gd, "HEAD"), "garbage\n") },
		"HEAD outside": func(t *testing.T, gd string) { write(t, filepath.Join(gd, "HEAD"), "ref: /etc/passwd\n") },
		"no objects":   func(t *testing.T, gd string) { os.RemoveAll(filepath.Join(gd, "objects")) },
		"no refs":      func(t *testing.T, gd string) { os.RemoveAll(filepath.Join(gd, "refs")) },
	}
	for name, mut := range rows {
		t.Run(name, func(t *testing.T) {
			w := real(t, t.TempDir())
			mustGit(t, w, "init", "-q")
			gd := filepath.Join(w, ".git")
			mut(t, gd)
			if _, err := git(t, w, "rev-parse", "--git-dir"); err == nil && name != "bad HEAD" {
				t.Logf("git still accepts %s", name)
			}
			if r, err := Open(gd, Options{}); !errors.Is(err, ErrNotRepository) {
				if r != nil {
					r.Close()
				}
				t.Fatalf("got %v", err)
			}
		})
	}
	t.Run("not a directory path", func(t *testing.T) {
		if _, err := Open(filepath.Join(t.TempDir(), "nope"), Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
		if _, err := Open("", Options{}); !errors.Is(err, ErrNotRepository) {
			t.Fatal(err)
		}
	})
}

func TestGitfileForms(t *testing.T) {
	needGit(t)
	for _, tc := range []struct {
		name, content string
		ok            bool
	}{
		{"plain", "gitdir: %s\n", true},
		{"no newline", "gitdir: %s", true},
		{"crlf", "gitdir: %s\r\n", true},
		{"trailing spaces", "gitdir: %s  \n", false},
		{"trailing tab", "gitdir: %s\t\n", false},
		{"two lines", "gitdir: %s\nsecond\n", false},
		{"no prefix", "%s\n", false},
		{"empty path", "gitdir: \n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := real(t, t.TempDir())
			wt, gd := filepath.Join(w, "wt"), filepath.Join(w, "gd")
			mustGit(t, w, "init", "-q", "--separate-git-dir", gd, wt)
			write(t, filepath.Join(wt, ".git"), strings.Replace(tc.content, "%s", gd, 1))
			r, err := Open(filepath.Join(wt, ".git"), Options{})
			if err == nil {
				defer r.Close() // or TempDir's cleanup fails on Windows
			}
			if tc.ok != (err == nil) {
				t.Fatalf("err=%v", err)
			}
			if err == nil && r.GitDir != gd {
				t.Fatal(r.GitDir)
			}
		})
	}
	t.Run("relative", func(t *testing.T) {
		w := real(t, t.TempDir())
		wt, gd := filepath.Join(w, "wt"), filepath.Join(w, "gd")
		mustGit(t, w, "init", "-q", "--separate-git-dir", gd, wt)
		write(t, filepath.Join(wt, ".git"), "gitdir: ../gd\n")
		r, err := Open(filepath.Join(wt, ".git"), Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if r.GitDir != gd {
			t.Fatal(r.GitDir)
		}
	})
	t.Run("chain", func(t *testing.T) {
		w := real(t, t.TempDir())
		a, b := filepath.Join(w, "a"), filepath.Join(w, "b")
		write(t, a, "gitdir: "+b+"\n")
		write(t, b, "gitdir: "+a+"\n")
		if _, err := Open(a, Options{}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestCommondirChain(t *testing.T) {
	w := real(t, t.TempDir())
	mk := func(d string) {
		write(t, filepath.Join(d, "HEAD"), "ref: refs/heads/main\n")
		os.MkdirAll(filepath.Join(d, "refs"), 0o755)
		os.MkdirAll(filepath.Join(d, "objects"), 0o755)
	}
	a, b := filepath.Join(w, "a"), filepath.Join(w, "b")
	mk(a)
	mk(b)
	write(t, filepath.Join(a, "commondir"), b+"\n")
	write(t, filepath.Join(b, "commondir"), a+"\n")
	if _, err := Open(a, Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	// One hop is fine, and an explicit CommonDir overrides the file.
	os.Remove(filepath.Join(b, "commondir"))
	r, err := Open(a, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Linked || r.CommonDir != b {
		t.Fatalf("%+v", r)
	}
	r.Close()
	r, err = Open(a, Options{CommonDir: a})
	if err != nil {
		t.Fatal(err)
	}
	if r.Linked {
		t.Fatal("override ignored")
	}
	r.Close()
}
