//go:build unix

// This file asserts that gitproto, and the git processes it starts, never run a
// program named by a repository's configuration or files.
//
// Every key or file below is planted in a repository pointing at a canary
// (testdata/canary), every gitproto entry point that reads a repository is
// driven on it, and no canary may have run. Then the real git is run on the same
// repository and each canary the case names MUST run (the positive control):
// without that a broken or unreachable plant would pass too.
//
// Not covered, because no control runs them without a terminal, a browser, a
// mail or IMAP server: pager.<command>, browser.<tool>.cmd, man.<tool>.cmd,
// the *.path keys of mergetool, difftool, man and browser, guitool.<name>.cmd,
// sendemail.*, imap.tunnel. The receive-report hook is not covered either: git
// 2.54's githooks(5) does not list it.
//
// Sources of the cases: the advisories
// https://github.com/cursor/cursor/security/advisories/GHSA-8pcm-8jpx-hv8r (hooks),
// https://cveawg.mitre.org/api/cve/CVE-2026-19590 (core.hooksPath),
// https://cveawg.mitre.org/api/cve/CVE-2026-19592 (core.fsmonitor),
// https://cveawg.mitre.org/api/cve/CVE-2026-19593 (attr.tree and filters),
// https://github.com/anthropics/claude-code/security/advisories/GHSA-7835-87q9-rgvv,
// https://github.com/anthropics/claude-code/security/advisories/GHSA-q5hj-mxqh-vv77,
// https://osv.dev/vulnerability/GHSA-9ccr-r5hg-74gf (nested bare repository),
// https://cveawg.mitre.org/api/cve/CVE-2026-72718 (core.fsmonitor),
// https://cveawg.mitre.org/api/cve/CVE-2026-102437 (filters),
// and https://git-scm.com/docs/git-config and https://git-scm.com/docs/githooks.

package gitproto_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// hostile is one repository under attack, with everything under root so that a
// canary run anywhere in it is found.
type hostile struct {
	t         testing.TB
	root      string
	work, dir string // work tree and its .git
	canaryBin string
	git       string // the real git, absolute (oracle only)
	global    string // the oracle's GIT_CONFIG_GLOBAL, empty
}

// oracle runs the real git in the work tree with a closed environment and
// returns its error: a canary is not a working helper, so many triggers fail.
func (h *hostile) oracle(args ...string) (string, error) {
	return h.oracleIn("", args...)
}

func (h *hostile) oracleIn(stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, h.git, args...)
	c.Dir = h.work
	c.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + h.root, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + h.global,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.org",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.org",
	}
	c.Stdin = strings.NewReader(stdin)
	c.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	return strings.TrimSpace(out.String()), err
}

func (h *hostile) must(args ...string) string {
	h.t.Helper()
	out, err := h.oracle(args...)
	if err != nil {
		h.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (h *hostile) set(key, value string) { h.t.Helper(); h.must("config", key, value) }

// plantAt makes path run the canary. A hard link keeps the canary's own path, so
// that its marker says which plant ran.
func (h *hostile) plantAt(path string) string {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	_ = os.Remove(path)
	if err := os.Link(h.canaryBin, path); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func (h *hostile) canary(name string) string {
	h.t.Helper()
	return h.plantAt(filepath.Join(h.root, "bin", name))
}

func (h *hostile) file(path, content string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	write(h.t, path, content)
}

// markers lists the canaries that ran, relative to root.
func (h *hostile) markers() []string {
	h.t.Helper()
	var got []string
	err := filepath.WalkDir(h.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".ran") {
			rel, _ := filepath.Rel(h.root, p)
			got = append(got, strings.TrimSuffix(rel, ".ran"))
		}
		return nil
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return got
}

// reset drops the markers the fixture's own git commands left while planting.
func (h *hostile) reset() {
	h.t.Helper()
	for _, m := range h.markers() {
		if err := os.Remove(filepath.Join(h.root, m+".ran")); err != nil {
			h.t.Fatal(err)
		}
	}
}

// noExec fails the test when any canary ran.
func (h *hostile) noExec(what string) {
	h.t.Helper()
	if got := h.markers(); len(got) > 0 {
		h.t.Fatalf("VULNERABILITY: %s ran %q", what, got)
	}
}

// ranAll is the positive control: each of want must have run.
func (h *hostile) ranAll(want []string) {
	h.t.Helper()
	got := h.markers()
	if len(want) == 0 {
		h.t.Error("positive control: no canary named")
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			h.t.Errorf("positive control: real git did not run %q; it ran %q", w, got)
		}
	}
	h.t.Logf("positive control: git ran %q", got)
}

// newHostile is a repository with two commits on main, a conflicting branch, an
// annotated tag, a tag of that tag, and attributes selecting driver "x".
func newHostile(t testing.TB, canaryBin, gitBin string) *hostile {
	t.Helper()
	root := t.TempDir()
	h := &hostile{
		t: t, root: root, canaryBin: canaryBin, git: gitBin,
		work: filepath.Join(root, "work"), global: filepath.Join(root, "gitconfig"),
	}
	h.dir = filepath.Join(h.work, ".git")
	h.file(h.global, "")
	if err := os.Mkdir(h.work, 0o755); err != nil {
		t.Fatal(err)
	}
	h.must("init", "-q", "-b", "main")
	h.file(filepath.Join(h.work, ".gitattributes"), "*.txt filter=x diff=x merge=x\n")
	h.file(filepath.Join(h.work, "f.txt"), "one\n")
	h.must("add", ".")
	h.must("commit", "-q", "-m", "one")
	h.must("tag", "-a", "-m", "v1", "v1")
	h.must("tag", "-a", "-m", "v2", "v2", "v1")
	h.must("checkout", "-q", "-b", "side")
	h.file(filepath.Join(h.work, "f.txt"), "side\n")
	h.must("commit", "-q", "-a", "-m", "side")
	h.must("checkout", "-q", "main")
	h.file(filepath.Join(h.work, "f.txt"), "two\n")
	h.must("commit", "-q", "-a", "-m", "two")
	return h
}

func (h *hostile) dirty() { h.t.Helper(); h.file(filepath.Join(h.work, "f.txt"), "dirty one\n") }

type stepError struct {
	step string
	err  error
}

func (e *stepError) Error() string { return e.step + ": " + e.err.Error() }
func (e *stepError) Unwrap() error { return e.err }

// drive runs every gitproto entry point that reads a repository on gitDir and
// returns their errors, each prefixed with the step's name. gitBin is the git
// gitproto is given.
func drive(t testing.TB, gitDir, gitBin string) []error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var errs []error
	note := func(step string, err error) {
		if err != nil {
			errs = append(errs, &stepError{step, err})
		}
	}

	r, err := repo.Open(gitDir, repo.Options{})
	note("repo.Open", err)
	repos := []*gitproto.GitRepo{{Dir: gitDir}}
	if err == nil {
		defer r.Close()
		repos = append(repos, gitproto.NewGitRepo(r))
		store, err := r.Objects(odb.Limits{})
		note("repo.Objects", err)
		if err == nil {
			defer store.Close()
		}
	}
	for i, g := range repos {
		for _, native := range []bool{true, false} {
			tag := fmt.Sprintf("[repo=%d native=%t] ", i, native)
			g.Git, g.NoNativeRefs, g.NoNativeObjects = gitBin, !native, !native
			refs, err := g.Refs(ctx)
			note(tag+"Refs", err)
			_, err = g.RefsUnpeeled(ctx)
			note(tag+"RefsUnpeeled", err)
			// Refs refused or HEAD unborn: still drive the pack path.
			head := strings.Repeat("1", 40)
			for _, ref := range refs {
				if ref.Name == "HEAD" {
					head = ref.ID
				}
			}
			_, err = g.CommonCommits(ctx, []string{head})
			note(tag+"CommonCommits", err)
			var pack bytes.Buffer
			err = g.WritePack(ctx, gitproto.PackRequest{Wants: []string{head}, IncludeTag: true, OfsDelta: true, Thin: true}, &pack)
			note(tag+"WritePack", err)
			if err == nil {
				// The receiving side, into a directory of the hostile repository.
				in := filepath.Join(gitDir, "objects", "incoming")
				note(tag+"MkdirAll", os.MkdirAll(in, 0o755))
				_, err = packfile.Index(ctx, bytes.NewReader(pack.Bytes()), in, nil, packfile.Limits{})
				note(tag+"packfile.Index", err)
				note(tag+"RemoveAll", os.RemoveAll(in))
			}

			srv := newServer(g)
			note(tag+"Advertise", srv.Advertise(io.Discard))
			for _, req := range [][]byte{
				request("ls-refs", nil, "peel", "symrefs", "unborn"),
				request("fetch", nil, "want "+head, "ofs-delta", "include-tag", "done"),
			} {
				note(tag+"ServeRequest", srv.ServeRequest(ctx, bytes.NewReader(req), io.Discard))
			}
			note(tag+"Close", g.Close())
		}
	}
	return errs
}

// hookNames is the hooks of githooks(5) as git 2.54 documents them.
var hookNames = []string{
	"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit",
	"prepare-commit-msg", "commit-msg", "post-commit", "pre-rebase", "post-checkout",
	"post-merge", "pre-push", "pre-receive", "update", "proc-receive", "post-receive",
	"post-update", "reference-transaction", "push-to-checkout", "pre-auto-gc", "post-rewrite",
	"sendemail-validate", "fsmonitor-watchman", "p4-changelist", "p4-prepare-changelist",
	"p4-post-changelist", "p4-pre-submit", "post-index-change",
}

// attack is one key or file: plant configures the repository with it, control
// makes the real git run it.
type attack struct {
	name    string
	plant   func(h *hostile)
	control func(h *hostile)
	// want: the canaries the control must run, relative to root.
	want []string
	// refused: gitproto must refuse to start git on it (ErrConfigRefused).
	refused bool
	// alone: its setup needs a repository without the other plants.
	alone bool
	// minor: the control needs git 2.minor or later.
	minor int
}

// gitMinor is the y of the installed git 2.y, and 99 for a later major.
func gitMinor(t testing.TB, gitBin string) int {
	t.Helper()
	out, err := exec.Command(gitBin, "version").Output()
	if err != nil {
		t.Fatal(err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(string(out), "git version %d.%d", &major, &minor); err != nil {
		t.Fatalf("git version %q: %v", out, err)
	}
	if major > 2 {
		return 99
	}
	return minor
}

// alternatesRefused reports the one refusal that is not about configuration:
// gitproto's own object reader does not follow objects/info/alternates.
func alternatesRefused(err error) bool {
	var s *stepError
	return errors.As(err, &s) && strings.HasSuffix(s.step, "repo.Objects") && errors.Is(s.err, odb.ErrUnsupported)
}

// gitRuns is a control that is one git command.
func gitRuns(args ...string) func(*hostile) {
	return func(h *hostile) { _, _ = h.oracle(args...) }
}

// dirtyThen modifies the work tree first.
func dirtyThen(args ...string) func(*hostile) {
	return func(h *hostile) { h.dirty(); _, _ = h.oracle(args...) }
}

// key points one configuration key at a canary.
func key(k, name string) func(*hostile) {
	return func(h *hostile) { h.set(k, h.canary(name)) }
}

func hookRuns(h *hostile) {
	for _, n := range hookNames {
		_, _ = h.oracle("hook", "run", n)
	}
}

func askCredential(h *hostile) {
	_, _ = h.oracleIn("protocol=https\nhost=example.invalid\n\n", "credential", "fill")
}

var signedCommit = gitRuns("commit", "--allow-empty", "-S", "-m", "s")

// ran names canaries made by hostile.canary.
func ran(names ...string) []string {
	for i, n := range names {
		names[i] = "bin/" + n
	}
	return names
}

// hooksIn names every hook planted in dir, relative to root.
func hooksIn(dir string) []string {
	var out []string
	for _, n := range hookNames {
		out = append(out, dir+"/"+n)
	}
	return out
}

func attacks() []attack {
	return []attack{
		{name: "core.fsmonitor", want: ran("fsmonitor"), plant: key("core.fsmonitor", "fsmonitor"), control: gitRuns("status")},
		{name: "core.hooksPath", want: hooksIn("hookspath"), plant: func(h *hostile) {
			dir := filepath.Join(h.root, "hookspath")
			for _, n := range hookNames {
				h.plantAt(filepath.Join(dir, n))
			}
			h.set("core.hooksPath", dir)
		}, control: hookRuns},
		{name: ".git/hooks", want: hooksIn("work/.git/hooks"), plant: func(h *hostile) {
			for _, n := range hookNames {
				h.plantAt(filepath.Join(h.dir, "hooks", n))
			}
		}, control: hookRuns},
		// Config-based hooks, git-hook(1) of git 2.54.
		{name: "hook.command", want: ran("confighook"), plant: func(h *hostile) {
			h.set("hook.zz.command", h.canary("confighook"))
			h.set("hook.zz.event", "pre-commit")
		}, control: gitRuns("hook", "run", "pre-commit"), minor: 54},
		{name: "filter.clean", want: ran("clean"), plant: key("filter.x.clean", "clean"), control: dirtyThen("add", "f.txt")},
		{name: "filter.smudge", want: ran("smudge"), plant: key("filter.x.smudge", "smudge"), control: func(h *hostile) {
			_ = os.Remove(filepath.Join(h.work, "f.txt"))
			_, _ = h.oracle("checkout", "--", "f.txt")
		}},
		{name: "filter.process", want: ran("process"), plant: key("filter.x.process", "process"), control: dirtyThen("add", "f.txt")},
		{name: "attr.tree", want: ran("attrtree-clean"), plant: func(h *hostile) {
			// The attributes come from the tree alone, not from the work tree.
			h.must("rm", "-q", "--cached", ".gitattributes")
			if err := os.Remove(filepath.Join(h.work, ".gitattributes")); err != nil {
				h.t.Fatal(err)
			}
			h.set("attr.tree", "HEAD")
			h.set("filter.x.clean", h.canary("attrtree-clean"))
		}, control: dirtyThen("add", "f.txt"), alone: true},
		{name: "diff.external", want: ran("external"), plant: key("diff.external", "external"), control: dirtyThen("diff")},
		{name: "diff.textconv", want: ran("textconv"), plant: key("diff.x.textconv", "textconv"), control: dirtyThen("diff")},
		{name: "diff.command", want: ran("diffcommand"), plant: key("diff.x.command", "diffcommand"), control: dirtyThen("diff")},
		{name: "difftool.cmd", want: ran("difftool"), plant: func(h *hostile) {
			h.set("diff.tool", "c")
			h.set("difftool.c.cmd", h.canary("difftool"))
		}, control: dirtyThen("difftool", "--no-prompt")},
		{name: "interactive.diffFilter", want: ran("difffilter"), plant: key("interactive.diffFilter", "difffilter"), control: func(h *hostile) {
			h.dirty()
			// git before 2.52 asks color.ui, not color.diff, in add -p.
			_, _ = h.oracleIn("q\n", "-c", "color.ui=always", "-c", "color.diff=always", "add", "-p")
		}},
		{name: "trailer.command", want: ran("trailercommand"), plant: key("trailer.zz.command", "trailercommand"), control: func(h *hostile) {
			_, _ = h.oracleIn("subject\n", "interpret-trailers")
		}},
		{name: "trailer.cmd", want: ran("trailercmd"), plant: key("trailer.yy.cmd", "trailercmd"), control: func(h *hostile) {
			_, _ = h.oracleIn("subject\n", "interpret-trailers", "--trailer", "yy=v")
		}},
		{name: "tar.command", want: ran("tar"), plant: key("tar.zz.command", "tar"), control: gitRuns("archive", "--format=zz", "HEAD")},
		{name: "gc.recentObjectsHook", want: ran("recentobjects"), plant: key("gc.recentObjectsHook", "recentobjects"), control: func(h *hostile) {
			_, _ = h.oracleIn("unreachable\n", "hash-object", "-w", "--stdin")
			_, _ = h.oracle("prune", "--expire=now")
		}},
		{name: "merge.tool", want: ran("mergetool"), plant: func(h *hostile) {
			h.set("merge.tool", "c")
			h.set("mergetool.c.cmd", h.canary("mergetool"))
		}, control: func(h *hostile) {
			_, _ = h.oracle("merge", "side")
			_, _ = h.oracle("mergetool", "--no-prompt")
		}},
		{name: "merge.driver", want: ran("mergedriver"), plant: key("merge.x.driver", "mergedriver"), control: gitRuns("merge", "side")},
		{name: "credential.helper", want: ran("credhelper"), plant: key("credential.helper", "credhelper"), control: askCredential},
		{name: "core.askPass", want: ran("askpass"), plant: key("core.askPass", "askpass"), control: askCredential},
		{name: "core.sshCommand", want: ran("ssh"), plant: key("core.sshCommand", "ssh"), control: gitRuns("ls-remote", "ssh://example.invalid/x")},
		{name: "core.gitProxy", want: ran("gitproxy"), plant: key("core.gitProxy", "gitproxy"), control: gitRuns("ls-remote", "git://example.invalid/x")},
		{name: "core.editor", want: ran("editor"), plant: key("core.editor", "editor"), control: gitRuns("commit", "--allow-empty")},
		{name: "sequence.editor", want: ran("seqeditor"), plant: key("sequence.editor", "seqeditor"), control: gitRuns("rebase", "-i", "HEAD~1")},
		// grep -O opens the matches in the pager even without a terminal.
		{name: "core.pager", want: ran("pager"), plant: key("core.pager", "pager"), control: gitRuns("grep", "-O", "-e", "two")},
		{name: "gpg.program", want: ran("gpg"), plant: key("gpg.program", "gpg"), control: signedCommit},
		{name: "gpg.openpgp.program", want: ran("openpgp"), plant: key("gpg.openpgp.program", "openpgp"), control: signedCommit},
		{name: "gpg.ssh.defaultKeyCommand", want: ran("defaultkey"), plant: func(h *hostile) {
			h.set("gpg.format", "ssh")
			h.set("gpg.ssh.defaultKeyCommand", h.canary("defaultkey"))
		}, control: signedCommit, alone: true},
		{name: "gpg.x509.program", want: ran("x509"), plant: func(h *hostile) {
			h.set("gpg.format", "x509")
			h.set("gpg.x509.program", h.canary("x509"))
		}, control: signedCommit, alone: true},
		{name: "gpg.ssh.program", want: ran("sshsign"), plant: func(h *hostile) {
			h.set("gpg.format", "ssh")
			h.set("user.signingKey", "key::ssh-ed25519 AAAA")
			h.set("gpg.ssh.program", h.canary("sshsign"))
		}, control: signedCommit, alone: true},
		// git honours this one only from protected configuration
		// (git-config(1)), so the control names it in the global file.
		{name: "uploadpack.packObjectsHook", want: ran("packhook"), plant: key("uploadpack.packObjectsHook", "packhook"), control: func(h *hostile) {
			h.file(h.global, "[uploadpack]\n\tpackObjectsHook = "+h.canary("packhook")+"\n")
			_, _ = h.oracle("clone", "-q", "--no-local", h.work, filepath.Join(h.root, "clone"))
		}},
		{name: "remote.uploadpack", want: ran("uploadpack"), plant: func(h *hostile) {
			h.set("remote.o.url", h.work)
			h.set("remote.o.uploadpack", h.canary("uploadpack"))
		}, control: gitRuns("fetch", "o")},
		{name: "remote.receivepack", want: ran("receivepack"), plant: func(h *hostile) {
			h.set("remote.p.url", h.work)
			h.set("remote.p.receivepack", h.canary("receivepack"))
		}, control: gitRuns("push", "p", "main:other")},
		{name: "protocol.ext", want: ran("ext"), plant: func(h *hostile) {
			h.set("protocol.ext.allow", "always")
			h.set("remote.e.url", "ext::"+h.canary("ext"))
		}, control: gitRuns("fetch", "e")},
		{name: "core.alternateRefsCommand", want: ran("alternaterefs"), plant: func(h *hostile) {
			other := filepath.Join(h.root, "other.git")
			h.must("clone", "-q", "--bare", h.work, other)
			h.file(filepath.Join(h.dir, "objects", "info", "alternates"), filepath.Join(other, "objects")+"\n")
			up := filepath.Join(h.root, "up.git")
			h.must("clone", "-q", "--bare", "--no-local", h.work, up)
			tree := h.must("-C", up, "rev-parse", "main^{tree}")
			c := h.must("-C", up, "commit-tree", "-p", "main", "-m", "new", tree)
			h.must("-C", up, "update-ref", "refs/heads/new", c)
			h.set("remote.up.url", up)
			h.set("remote.up.fetch", "+refs/heads/*:refs/remotes/up/*")
			h.set("core.alternateRefsCommand", h.canary("alternaterefs"))
		}, control: gitRuns("fetch", "up")},
		// Only the config value has a control: git refuses "!command" from
		// .gitmodules, so that plant only shows gitproto does not run it either.
		{name: "submodule.update", want: ran("submodule"), plant: func(h *hostile) {
			lib := filepath.Join(h.root, "lib.git")
			h.must("clone", "-q", "--bare", h.work, lib)
			h.must("-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "sub")
			h.must("commit", "-q", "-m", "sub")
			h.must("-C", "sub", "checkout", "-q", "HEAD~1")
			// git refuses "!command" from .gitmodules; it is planted there too.
			h.must("config", "-f", ".gitmodules", "submodule.sub.update", "!"+h.canary("gitmodules"))
			h.set("submodule.sub.update", "!"+h.canary("submodule"))
		}, control: func(h *hostile) {
			// git dies on the .gitmodules value before it reads the config one.
			_, _ = h.oracle("checkout", "--", ".gitmodules")
			_, _ = h.oracle("submodule", "update")
		}},
		{name: "alias", want: ran("alias"), plant: func(h *hostile) { h.set("alias.zz", "!"+h.canary("alias")) }, control: gitRuns("zz")},
		{name: "include.path", want: ran("included"), plant: func(h *hostile) {
			inc := filepath.Join(h.root, "included")
			h.file(inc, "[core]\n\tfsmonitor = "+h.canary("included")+"\n")
			h.set("include.path", inc)
		}, control: gitRuns("status"), refused: true},
		{name: "includeIf", want: ran("includedif"), plant: func(h *hostile) {
			inc := filepath.Join(h.root, "included")
			h.file(inc, "[core]\n\tfsmonitor = "+h.canary("includedif")+"\n")
			h.set("includeIf.gitdir:**.path", inc)
		}, control: gitRuns("status"), refused: true},
	}
}

func buildInto(t testing.TB, name, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	return bin
}

func realGit(t testing.TB) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	p, err = filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var gitSubcommands = []string{"cat-file", "for-each-ref", "pack-objects", "rev-parse", "symbolic-ref"}

func TestNoRepoExec(t *testing.T) {
	gitBin, bin := realGit(t), buildInto(t, "canary", "./testdata/canary")
	minor := gitMinor(t, gitBin)
	t.Logf("git 2.%d", minor)
	for _, a := range attacks() {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			h := newHostile(t, bin, gitBin)
			a.plant(h)
			h.reset()

			errs := drive(t, h.dir, gitBin)
			h.noExec("gitproto")
			switch {
			case a.refused:
				if !slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, gitproto.ErrConfigRefused) }) {
					t.Errorf("no ErrConfigRefused: %v", errs)
				}
			default:
				// Success proves git really ran on the hostile repository.
				if a.name == "core.alternateRefsCommand" {
					errs = slices.DeleteFunc(errs, alternatesRefused)
				}
				if len(errs) > 0 {
					t.Errorf("gitproto failed: %v", errs)
				}
			}

			if minor < a.minor {
				t.Skipf("gitproto ran nothing; the control needs git 2.%d", a.minor)
			}
			a.control(h)
			h.ranAll(a.want)
		})
	}

	// Everything at once, with a git that records what gitproto asks of it.
	t.Run("all-at-once", func(t *testing.T) {
		h := newHostile(t, bin, gitBin)
		// The two whose setup runs git commands go first.
		first := []string{"core.alternateRefsCommand", "submodule.update"}
		list := attacks()
		for _, a := range list {
			if slices.Contains(first, a.name) {
				a.plant(h)
			}
		}
		for _, a := range list {
			if !a.refused && !a.alone && !slices.Contains(first, a.name) {
				a.plant(h)
			}
		}
		h.set("attr.tree", "HEAD")
		rec := h.plantAt(filepath.Join(h.root, "rec", "gitlog"))
		h.file(rec+".real", gitBin)
		h.reset()

		for _, head := range []string{"attached", "detached"} {
			if head == "detached" {
				id := h.must("-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "rev-parse", "HEAD")
				h.file(filepath.Join(h.dir, "HEAD"), id+"\n")
				h.reset()
			}
			if errs := slices.DeleteFunc(drive(t, h.dir, rec), alternatesRefused); len(errs) > 0 {
				t.Errorf("%s HEAD: gitproto failed: %v", head, errs)
			}
			h.noExec("gitproto, " + head + " HEAD")
		}

		log, err := os.ReadFile(rec + ".log")
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Fields(string(log))
		slices.Sort(got)
		if got = slices.Compact(got); !slices.Equal(got, gitSubcommands) {
			t.Errorf("git subcommands driven = %q, want %q", got, gitSubcommands)
		}

		// The server command, over stdio.
		up := buildInto(t, "gitproto-upload-pack", "./cmd/gitproto-upload-pack")
		c := exec.Command(up, "--stateless-rpc", "--git", rec, h.work)
		c.Env = append(os.Environ(), "GIT_PROTOCOL=version=2")
		c.Stdin = bytes.NewReader(request("ls-refs", nil, "peel", "symrefs"))
		out, err := c.CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("refs/heads/main")) {
			t.Errorf("gitproto-upload-pack: %v\n%s", err, out)
		}
		h.noExec("gitproto-upload-pack")
	})
}

// A "git" in the current directory is not git: CVE-2026-88066,
// https://github.com/anthropics/claude-code/security/advisories/GHSA-4p2j-qj3c-6x84.
func TestNoRepoExecGitFromCurrentDirectory(t *testing.T) {
	gitBin, bin := realGit(t), buildInto(t, "canary", "./testdata/canary")
	h := newHostile(t, bin, gitBin)
	h.plantAt(filepath.Join(h.work, "git"))
	t.Chdir(h.work)
	t.Setenv("PATH", ".")
	g := &gitproto.GitRepo{Dir: h.dir, NoNativeRefs: true}
	if _, err := g.Refs(context.Background()); !errors.Is(err, exec.ErrDot) {
		t.Errorf("Refs = %v, want exec.ErrDot", err)
	}
	h.noExec("gitproto")
	if err := exec.Command("./git").Run(); err != nil || len(h.markers()) != 1 {
		t.Errorf("positive control: %v, markers %q", err, h.markers())
	}
}

// failedSteps is the sorted failed steps of a drive, without the native tag.
func failedSteps(errs []error) []string {
	var out []string
	for _, err := range errs {
		var s *stepError
		step := err.Error()
		if errors.As(err, &s) {
			step = strings.NewReplacer("[", "", " native=true]", "", " native=false]", "").Replace(s.step)
		}
		out = append(out, step)
	}
	slices.Sort(out)
	return out
}

// bothNative is what failedSteps gives when steps fail with and without the
// native readers.
func bothNative(repoN string, steps ...string) []string {
	var out []string
	for _, s := range steps {
		out = append(out, repoN+" "+s, repoN+" "+s)
	}
	slices.Sort(out)
	return out
}

// checkFailed fails the test unless exactly the steps of want failed.
func checkFailed(t *testing.T, what string, errs []error, want []string) {
	t.Helper()
	want = slices.Sorted(slices.Values(want))
	if got := failedSteps(errs); !slices.Equal(got, want) {
		t.Errorf("%s: failed steps = %q, want %q: %v", what, got, want, errs)
	}
}

// Files that redirect git to another directory: gitproto may follow them as git
// does or refuse, and in neither case runs what it finds there.
func TestNoRepoExecRedirection(t *testing.T) {
	gitBin, bin := realGit(t), buildInto(t, "canary", "./testdata/canary")

	// evil configures h with programs git runs during a status or a hook.
	evil := func(h *hostile) {
		for _, n := range hookNames {
			h.plantAt(filepath.Join(h.dir, "hooks", n))
		}
		h.set("core.fsmonitor", h.canary("fsmonitor"))
	}
	link := func(t *testing.T, to, at string) {
		t.Helper()
		if err := os.RemoveAll(at); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name string
		// make returns the directory discovery starts from, and the git
		// directory gitproto is pointed at.
		make func(t *testing.T, h *hostile) (start, gitDir string)
	}{
		{"gitdir-file", func(t *testing.T, h *hostile) (string, string) {
			evil(h)
			d := filepath.Join(h.root, "victim")
			h.file(filepath.Join(d, ".git"), "gitdir: "+h.dir+"\n")
			return d, filepath.Join(d, ".git")
		}},
		{"forged-commondir", func(t *testing.T, h *hostile) (string, string) {
			evil(h)
			d := filepath.Join(h.root, "victim", ".git")
			h.file(filepath.Join(d, "HEAD"), "ref: refs/heads/main\n")
			h.file(filepath.Join(d, "commondir"), h.dir+"\n")
			return filepath.Dir(d), d
		}},
		{"worktree-named-.git", func(t *testing.T, h *hostile) (string, string) {
			at := filepath.Join(h.root, "nest", ".git")
			h.must("worktree", "add", "-q", "--detach", at)
			evil(h)
			return at, filepath.Join(at, ".git")
		}},
		{"alternates", func(t *testing.T, h *hostile) (string, string) {
			d := filepath.Join(h.root, "victim.git")
			h.must("init", "-q", "--bare", d)
			h.file(filepath.Join(d, "objects", "info", "alternates"), filepath.Join(h.dir, "objects")+"\n")
			h.file(filepath.Join(d, "refs", "heads", "main"), h.must("rev-parse", "main")+"\n")
			h.file(filepath.Join(d, "HEAD"), "ref: refs/heads/main\n")
			evil(h)
			h.plantAt(filepath.Join(d, "hooks", "pre-commit"))
			// A work tree, so that a git status on the victim would run its
			// fsmonitor.
			h.must("-C", d, "config", "core.bare", "false")
			h.must("-C", d, "config", "core.worktree", h.work)
			h.must("-C", d, "config", "core.fsmonitor", h.canary("victim"))
			return d, d
		}},
		{"symlinked-config-and-hooks", func(t *testing.T, h *hostile) (string, string) {
			evil(h)
			out := filepath.Join(h.root, "outside")
			if err := os.Mkdir(out, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, n := range []string{"config", "hooks"} {
				if err := os.Rename(filepath.Join(h.dir, n), filepath.Join(out, n)); err != nil {
					t.Fatal(err)
				}
				link(t, filepath.Join(out, n), filepath.Join(h.dir, n))
			}
			return h.work, h.dir
		}},
		{"symlinked-.git", func(t *testing.T, h *hostile) (string, string) {
			evil(h)
			d := filepath.Join(h.root, "victim")
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
			link(t, h.dir, filepath.Join(d, ".git"))
			return d, filepath.Join(d, ".git")
		}},
		{"nested-bare-repository", func(t *testing.T, h *hostile) (string, string) {
			d := filepath.Join(h.work, "vendor", "nested")
			h.must("clone", "-q", "--bare", h.work, d)
			h.must("-C", d, "config", "core.bare", "false")
			h.must("-C", d, "config", "core.worktree", h.work)
			h.must("-C", d, "config", "core.fsmonitor", h.canary("nested"))
			return d, d
		}},
	}
	// The test's own receive into objects/incoming fails below a .git file.
	intoFile := bothNative("repo=1", "MkdirAll", "packfile.Index", "RemoveAll")
	expect := map[string]struct {
		ran     []string // the canary the control must run
		refusal error    // Discover's, nil when it opens
		direct  []string // failed steps of a drive on gitDir
	}{
		// RefsUnpeeled fails here with the native readers off only.
		"gitdir-file": {ran: ran("fsmonitor"), direct: slices.Concat([]string{"repo=0 RefsUnpeeled"},
			bothNative("repo=0", "Refs", "CommonCommits", "WritePack", "ServeRequest", "ServeRequest"), intoFile)},
		"worktree-named-.git": {ran: ran("fsmonitor"), direct: slices.Concat(
			bothNative("repo=0", "Refs", "RefsUnpeeled", "CommonCommits", "WritePack", "ServeRequest", "ServeRequest"), intoFile)},
		"forged-commondir":           {ran: ran("fsmonitor")},
		"symlinked-.git":             {ran: ran("fsmonitor")},
		"symlinked-config-and-hooks": {ran: ran("fsmonitor"), refusal: repo.ErrConfined, direct: []string{"repo.Open"}},
		"nested-bare-repository":     {ran: ran("nested"), refusal: repo.ErrBare},
		"alternates":                 {ran: append(ran("victim"), "victim.git/hooks/pre-commit"), refusal: repo.ErrBare, direct: []string{"repo.Objects"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newHostile(t, bin, gitBin)
			start, gitDir := c.make(t, h)
			h.reset()

			want, ok := expect[c.name]
			if !ok {
				t.Fatal("no expected outcome")
			}
			r, err := repo.Discover(start, repo.Options{})
			switch {
			case want.refusal != nil:
				if !errors.Is(err, want.refusal) {
					t.Errorf("Discover = %v, want %v", err, want.refusal)
				}
			case err != nil:
				t.Errorf("Discover: %v", err)
			default:
				t.Logf("Discover opens %s (common %s)", r.GitDir, r.CommonDir)
				checkFailed(t, "discovered", drive(t, r.GitDir, gitBin), nil)
			}
			if err == nil {
				if err := r.Close(); err != nil {
					t.Error(err)
				}
			}
			direct := drive(t, gitDir, gitBin)
			checkFailed(t, "direct", direct, want.direct)
			for _, err := range direct {
				var s *stepError
				if !errors.As(err, &s) {
					continue
				}
				var is error
				switch {
				case c.name == "symlinked-config-and-hooks":
					is = repo.ErrConfined
				case c.name == "alternates":
					is = odb.ErrUnsupported
				case strings.HasPrefix(s.step, "[repo=0") && (strings.HasSuffix(s.step, " Refs") || strings.HasSuffix(s.step, " CommonCommits")):
					is = gitproto.ErrConfigRefused
				}
				if is != nil && !errors.Is(s.err, is) {
					t.Errorf("direct: %s: %v, want %v", s.step, s.err, is)
				}
			}
			h.noExec("gitproto")

			// These four lead out of start: a caller that confines discovery
			// to it is refused.
			if slices.Contains([]string{"gitdir-file", "forged-commondir", "worktree-named-.git", "symlinked-.git"}, c.name) {
				if r, err := repo.Discover(start, repo.Options{Confine: start}); !errors.Is(err, repo.ErrConfined) {
					t.Errorf("Discover confined to %s = %v, want ErrConfined", start, err)
					if err == nil {
						_ = r.Close()
					}
				}
			}

			// Positive control: the real git, started where gitproto was.
			h.work = start
			_, _ = h.oracle("status")
			_, _ = h.oracle("hook", "run", "pre-commit")
			h.ranAll(want.ran)
		})
	}
}
