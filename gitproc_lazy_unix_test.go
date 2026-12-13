//go:build unix

package gitproto_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
)

// promisorFixture configures a promisor remote whose upload-pack command touches
// a marker, and a ref naming an absent object; it returns the marker path.
func promisorFixture(t *testing.T, f *fixture) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "marker")
	git(t, f.Bare, "config", "core.repositoryformatversion", "1")
	git(t, f.Bare, "config", "extensions.partialclone", "origin")
	git(t, f.Bare, "config", "remote.origin.url", f.Work)
	git(t, f.Bare, "config", "remote.origin.promisor", "true")
	git(t, f.Bare, "config", "remote.origin.uploadpack", "touch "+marker+" #")
	write(t, filepath.Join(f.Bare, "refs", "heads", "ghost"), strings.Repeat("deadbeef", 5)+"\n")
	return marker
}

// git before 2.45 ignores GIT_NO_LAZY_FETCH, so the guarantee does not rest on it
// alone: with it unset (what an old git behaves like), GIT_ALLOW_PROTOCOL=none
// still keeps the promisor command from running. The control run without either
// shows the fixture is able to trigger a lazy fetch at all.
func TestAllowProtocolNoneStopsLazyFetchWithoutNoLazyFetch(t *testing.T) {
	f := newFixture(t)
	marker := promisorFixture(t, f)
	run := func(extra ...string) bool {
		_ = os.Remove(marker)
		c := exec.Command("git", "for-each-ref", "--format=%(*objecttype)")
		c.Env = append(append(os.Environ(), "GIT_DIR="+f.Bare, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_NO_LAZY_FETCH=0"), extra...)
		_ = c.Run()
		_, err := os.Stat(marker)
		return err == nil
	}
	if !run() {
		t.Skip("this git does not lazy-fetch for the listing; nothing to guard")
	}
	if run("GIT_ALLOW_PROTOCOL=-") {
		t.Error("GIT_ALLOW_PROTOCOL=- did not stop the lazy fetch")
	}
}

// "none" is itself a helper name: with GIT_ALLOW_PROTOCOL=none, the URL none::x
// runs git-remote-none. The value GitRepo uses ("-") does not. Both runs use a
// fake helper on PATH that touches a marker; the first proves the hole exists
// on this git, the second proves the chosen value closes it.
func TestAllowProtocolValueNamesNoHelper(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	helper := filepath.Join(dir, "git-remote-none")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(allow string) bool {
		_ = os.Remove(marker)
		c := exec.Command("git", "ls-remote", "none::x")
		c.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ALLOW_PROTOCOL="+allow)
		_ = c.Run()
		_, err := os.Stat(marker)
		return err == nil
	}
	if !run("none") {
		t.Skip("this git does not run a helper named none under GIT_ALLOW_PROTOCOL=none")
	}
	if run("-") {
		t.Error("GIT_ALLOW_PROTOCOL=- still ran git-remote-none")
	}
}

// The environment GitRepo gives git carries both guards.
func TestCmdEnvironmentCarriesTheLazyFetchGuards(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	fake := filepath.Join(dir, "fakegit")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nenv > "+envFile+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	g := &gitproto.GitRepo{Dir: f.Bare, Git: fake, NoNativeRefs: true, GitTimeout: 20 * time.Second}
	_, _ = g.Refs(context.Background())
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	env := "\n" + string(b)
	for _, want := range []string{"\nGIT_NO_LAZY_FETCH=1\n", "\nGIT_ALLOW_PROTOCOL=-\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("git's environment lacks %q", strings.TrimSpace(want))
		}
	}
}
