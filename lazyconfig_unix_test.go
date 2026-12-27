//go:build unix

package gitproto_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
)

// sentinelGit is a stand-in for the git binary that records that it was
// started: a refused repository must never get here.
func sentinelGit(t *testing.T) (fake, marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "started")
	fake = filepath.Join(dir, "fakegit")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return fake, marker
}

func appendTo(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

// noPanic runs f and turns a panic into a test failure: a refusal that were
// missing would hand a nil command on, and that must read as a failed
// assertion, not as luck.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s panicked: %v", what, r)
		}
	}()
	f()
}

// oneID is a well-formed object id; the refusal comes before git could say
// whether it exists. Refs is not used to reach the refusal: it runs git in a
// goroutine, where a missing refusal would crash the binary beyond recover.
const oneID = "0123456789abcdef0123456789abcdef01234567"

func started(marker string) bool {
	_, err := os.Stat(marker)
	return err == nil
}

// A configuration naming a remote helper, a promisor remote or a partial clone
// is refused before git starts, whatever git is: GIT_NO_LAZY_FETCH=0 emulates a
// git older than 2.45, which ignores that variable, and GIT_ALLOW_PROTOCOL does
// not constrain a helper the config names.
func TestConfigNamingAHelperOrPromisorIsRefusedBeforeGitStarts(t *testing.T) {
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	cases := []struct {
		name, text, want string
	}{
		{"vcs", "[remote \"x\"]\n\tvcs = evil\n", "remote.x.vcs"},
		{"vcs mixed case", "[REMOTE \"x\"]\n\tVcS = evil\n", "remote.x.vcs"},
		{"promisor", "[remote \"x\"]\n\tpromisor = true\n", "remote.x.promisor"},
		{"promisor mixed case", "[Remote \"X\"]\n\tPROMISOR = false\n", "remote.X.promisor"},
		{"partialclonefilter of a remote", "[remote \"x\"]\n\tpartialCloneFilter = blob:none\n", "remote.x.partialclonefilter"},
		{"partialclonefilter of a remote mixed case", "[REMOTE \"x\"]\n\tPARTIALclonefilter = blob:none\n", "remote.x.partialclonefilter"},
		{"core partialclonefilter", "[core]\n\tpartialCloneFilter = blob:none\n", "core.partialclonefilter"},
		{"core partialclonefilter mixed case", "[CORE]\n\tPartialCloneFilter = blob:none\n", "core.partialclonefilter"},
		{"partialclone", "[extensions]\n\tpartialClone = x\n", "extensions.partialclone"},
		{"partialclone mixed case", "[EXTENSIONS]\n\tPartialCLONE = x\n", "extensions.partialclone"},
		{"include", "[include]\n\tpath = elsewhere\n", "include.path"},
		{"includeIf", "[includeIf \"gitdir:/\"]\n\tpath = elsewhere\n", "includeif.gitdir:/.path"},
		{"object format sha256", "[extensions]\n\tobjectFormat = sha256\n", "extensions.objectformat"},
		{"object format mixed case key", "[EXTENSIONS]\n\tOBJECTformat = sha256\n", "extensions.objectformat"},
		{"object format in capitals", "[extensions]\n\tobjectFormat = SHA1\n", "extensions.objectformat"},
		{"object format unknown", "[extensions]\n\tobjectFormat = sha3\n", "extensions.objectformat"},
		{"object format without a value", "[extensions]\n\tobjectFormat\n", "extensions.objectformat"},
		{"object format sha256 then sha1", "[extensions]\n\tobjectFormat = sha256\n\tobjectFormat = sha1\n", "extensions.objectformat"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			fake, marker := sentinelGit(t)
			appendTo(t, filepath.Join(f.Bare, "config"), c.text)
			g := &gitproto.GitRepo{Dir: f.Bare, Git: fake, NoNativeRefs: true, GitTimeout: 20 * time.Second}
			var err error
			noPanic(t, "CommonCommits", func() { _, err = g.CommonCommits(context.Background(), []string{oneID}) })
			var ce *gitproto.ConfigError
			if !errors.Is(err, gitproto.ErrConfigRefused) || !errors.As(err, &ce) {
				t.Fatalf("CommonCommits: %v, want a *ConfigError matching ErrConfigRefused", err)
			}
			if !strings.EqualFold(ce.Name, c.want) || ce.Line == 0 || filepath.Base(ce.File) != "config" {
				t.Errorf("ConfigError = %+v, want name %s on a line of config", ce, c.want)
			}
			if started(marker) {
				t.Error("git was started for a refused repository")
			}
			noPanic(t, "WritePack", func() {
				if err := g.WritePack(context.Background(), gitproto.PackRequest{}, io.Discard); !errors.Is(err, gitproto.ErrConfigRefused) {
					t.Errorf("WritePack: %v, want the same refusal", err)
				}
			})
			if started(marker) {
				t.Error("git was started by WritePack for a refused repository")
			}
		})
	}
}

// A repository git itself made with SHA-256 is refused by every method, natively
// and through git, with history and without. Without the refusal CommonCommits
// answered an empty list and no error, which a caller reads as "nothing in
// common", and Refs of a repository without a commit answered an unborn HEAD.
func TestSHA256RepositoryIsRefused(t *testing.T) {
	probe := exec.Command("git", "init", "-q", "--bare", "--object-format=sha256", filepath.Join(t.TempDir(), "probe.git"))
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("this git makes no SHA-256 repository: %v: %s", err, out)
	}
	for _, commit := range []bool{false, true} {
		for _, viaGit := range []bool{false, true} {
			t.Run(fmt.Sprintf("commit=%v,viaGit=%v", commit, viaGit), func(t *testing.T) {
				dir := t.TempDir()
				git(t, dir, "init", "-q", "-b", "main", "--object-format=sha256")
				if commit {
					git(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
					if id := git(t, dir, "rev-parse", "HEAD"); len(id) != 64 {
						t.Fatalf("HEAD is %q, want a 64-digit id", id)
					}
				}
				g := &gitproto.GitRepo{Dir: filepath.Join(dir, ".git"), NoNativeRefs: viaGit, NoNativeObjects: viaGit}
				defer g.Close()
				ctx := context.Background()
				if refs, err := g.Refs(ctx); !errors.Is(err, gitproto.ErrConfigRefused) {
					t.Errorf("Refs = %v, %v, want ErrConfigRefused", refs, err)
				}
				if refs, err := g.RefsUnpeeled(ctx); !errors.Is(err, gitproto.ErrConfigRefused) {
					t.Errorf("RefsUnpeeled = %v, %v, want ErrConfigRefused", refs, err)
				}
				if ids, err := g.CommonCommits(ctx, []string{oneID}); !errors.Is(err, gitproto.ErrConfigRefused) {
					t.Errorf("CommonCommits = %v, %v, want ErrConfigRefused", ids, err)
				}
				if err := g.WritePack(ctx, gitproto.PackRequest{}, io.Discard); !errors.Is(err, gitproto.ErrConfigRefused) {
					t.Errorf("WritePack: %v, want ErrConfigRefused", err)
				}
			})
		}
	}
}

// The same keys are found in config.worktree and in the common directory's
// config reached through commondir.
func TestConfigRefusalCoversWorktreeAndCommonDir(t *testing.T) {
	mk := func(t *testing.T) (gitdir, common string) {
		root := t.TempDir()
		common = filepath.Join(root, "common")
		gitdir = filepath.Join(root, "wt")
		for _, d := range []string{common, gitdir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(gitdir, "commondir"), "../common\n")
		return
	}
	poison := "[remote \"x\"]\n\tvcs = evil\n"
	for _, c := range []struct{ name, file string }{
		{"config.worktree of the git dir", "wt/config.worktree"},
		{"config of the common dir", "common/config"},
		{"config.worktree of the common dir", "common/config.worktree"},
	} {
		t.Run(c.name, func(t *testing.T) {
			gitdir, common := mk(t)
			fake, marker := sentinelGit(t)
			root := filepath.Dir(gitdir)
			_ = common
			write(t, filepath.Join(root, c.file), poison)
			g := &gitproto.GitRepo{Dir: gitdir, Git: fake, NoNativeRefs: true}
			var err error
			noPanic(t, "CommonCommits", func() { _, err = g.CommonCommits(context.Background(), []string{oneID}) })
			if !errors.Is(err, gitproto.ErrConfigRefused) {
				t.Fatalf("CommonCommits: %v, want ErrConfigRefused", err)
			}
			if started(marker) {
				t.Error("git was started")
			}
		})
	}
}

// A benign configuration is not refused, and a config the refusal cannot read
// is: not knowing what a config says is not a pass.
func TestBenignConfigRunsAndUnreadableIsRefused(t *testing.T) {
	f := newFixture(t)
	fake, marker := sentinelGit(t)
	appendTo(t, filepath.Join(f.Bare, "config"), "[remote \"x\"]\n\turl = /nowhere\n[extensions]\n\tobjectFormat = sha1\n"+
		// Neither is git's extensions.objectFormat.
		"[extensions \"\"]\n\tobjectFormat = sha256\n[core]\n\tobjectFormat = sha256\n")
	g := &gitproto.GitRepo{Dir: f.Bare, Git: fake, NoNativeRefs: true}
	_, _ = g.Refs(context.Background())
	if !started(marker) {
		t.Fatal("a benign config was refused")
	}
	_ = os.Remove(marker)
	appendTo(t, filepath.Join(f.Bare, "config"), "[broken\n")
	var err error
	noPanic(t, "CommonCommits", func() { _, err = g.CommonCommits(context.Background(), []string{oneID}) })
	if !errors.Is(err, gitproto.ErrConfigRefused) {
		t.Fatalf("unparseable config: %v, want ErrConfigRefused", err)
	}
	if started(marker) {
		t.Error("git was started over an unparseable config")
	}
}
