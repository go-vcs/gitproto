//go:build unix

package gitproto_test

import (
	"context"
	"errors"
	"io"
	"os"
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
			t.Errorf("%s crashed instead of answering: %v", what, r)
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
	appendTo(t, filepath.Join(f.Bare, "config"), "[remote \"x\"]\n\turl = /nowhere\n[extensions]\n\tobjectFormat = sha1\n")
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
