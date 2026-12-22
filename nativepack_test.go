package gitproto_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
)

// npSentinel is what the scripted git answers to pack-objects: a pack that
// carries it was written by git, not by the native writer.
const npSentinel = "SENTINEL-FROM-GIT"

// npFake returns a repository served with a scripted git that answers
// pack-objects with npSentinel, and the function that reads its call log.
func npFake(t *testing.T, f *fixture) (*gitproto.GitRepo, func() string) {
	t.Helper()
	bin := buildFakeGit(t)
	dir := filepath.Dir(bin)
	write(t, filepath.Join(dir, "pack-objects.out"), npSentinel)
	g := f.repo()
	g.Git = bin
	return g, func() string {
		b, err := os.ReadFile(filepath.Join(dir, "calls.log"))
		if err != nil {
			return ""
		}
		return string(b)
	}
}

func npRepack(t *testing.T, f *fixture) { t.Helper(); git(t, f.Bare, "repack", "-adfq") }

func npWrite(g *gitproto.GitRepo, req gitproto.PackRequest) ([]byte, error) {
	var b bytes.Buffer
	err := npSafeWrite(context.Background(), g, req, &b)
	return b.Bytes(), err
}

// npSafeWrite is WritePack with a crash turned into an error, so that a test
// asserts what a guard answers instead of dying with the process.
func npSafeWrite(ctx context.Context, g *gitproto.GitRepo, req gitproto.PackRequest, w io.Writer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("WritePack crashed instead of answering: %v", r)
		}
	}()
	return g.WritePack(ctx, req, w)
}

// stallWriter blocks its first Write until release is closed, and tells
// started once it is there.
type stallWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *stallWriter) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	<-s.release
	return len(p), nil
}

// TestNativePackWaitsForSlotUntilContextEnds: with the only writer slot taken,
// a second pack waits, and when its context ends it answers that context's
// error and writes nothing.
func TestNativePackWaitsForSlotUntilContextEnds(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g, _ := npFake(t, f)
	g.MaxPackWriters = 1
	req := gitproto.PackRequest{Wants: []string{f.Main}}
	sw := &stallWriter{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- npSafeWrite(context.Background(), g, req, sw) }()
	<-sw.started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var b bytes.Buffer
	err := npSafeWrite(ctx, g, req, &b)
	close(sw.release)
	if first := <-done; first != nil {
		t.Fatalf("the first pack failed: %v", first)
	}
	if !errors.Is(err, context.Canceled) || b.Len() != 0 {
		t.Fatalf("want Canceled and no bytes, got %v and %d bytes", err, b.Len())
	}
}

// npGitPack is the oracle: git pack-objects as the fallback runs it.
func npGitPack(t *testing.T, dir string, req gitproto.PackRequest) []byte {
	t.Helper()
	args := []string{"pack-objects", "--revs", "--stdout", "--quiet", "--threads=1"}
	if req.Thin {
		args = append(args, "--thin")
	}
	if req.OfsDelta {
		args = append(args, "--delta-base-offset")
	}
	if req.IncludeTag {
		args = append(args, "--include-tag")
	}
	var in strings.Builder
	for _, w := range req.Wants {
		in.WriteString(w + "\n")
	}
	for _, c := range req.Common {
		in.WriteString("^" + c + "\n")
	}
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	c.Stdin = strings.NewReader(in.String())
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, errb.String())
	}
	return out.Bytes()
}

func npObjects(t *testing.T, repo string) []string {
	t.Helper()
	out := git(t, repo, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	l := strings.Fields(out)
	sort.Strings(l)
	return l
}

func npRevList(t *testing.T, repo string, req gitproto.PackRequest) []string {
	t.Helper()
	args := append([]string{"rev-list", "--objects"}, req.Wants...)
	if len(req.Common) > 0 {
		args = append(args, "--not")
		args = append(args, req.Common...)
	}
	var ids []string
	for _, l := range strings.Split(git(t, repo, args...), "\n") {
		if fl := strings.Fields(l); len(fl) > 0 {
			ids = append(ids, fl[0])
		}
	}
	sort.Strings(ids)
	return ids
}

// TestNativePackAgainstGit checks the native pack with git as the oracle: the
// strict index-pack and fsck accept it, and its objects are the ones git lists.
func TestNativePackAgainstGit(t *testing.T) {
	for _, repacked := range []bool{false, true} {
		for _, tc := range []struct {
			name           string
			common, thin   bool
			ofs, includeTg bool
		}{
			{name: "full"},
			{name: "full-ofs", ofs: true},
			{name: "include-tag", ofs: true, includeTg: true},
			{name: "common", common: true, ofs: true},
			{name: "thin", common: true, thin: true, ofs: true},
		} {
			name := tc.name
			if repacked {
				name += "/repacked"
			}
			t.Run(name, func(t *testing.T) {
				f := newFixture(t)
				if repacked {
					npRepack(t, f)
				}
				req := gitproto.PackRequest{Wants: []string{f.Main, f.Topic}, Thin: tc.thin, OfsDelta: tc.ofs, IncludeTag: tc.includeTg}
				if tc.includeTg {
					req.Wants = []string{f.Main}
				}
				base := ""
				if tc.common {
					req.Common = []string{git(t, f.Bare, "rev-parse", f.Main+"~1")}
					base = f.Bare
				}
				g := f.repo()
				g.Git = noGit(t) // native, whatever the reuse ratio
				pack, err := npWrite(g, req)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.HasPrefix(pack, []byte("PACK")) {
					t.Fatalf("not a pack: %q", pack[:min(len(pack), 16)])
				}
				dst := indexPack(t, pack, tc.thin, base)
				git(t, dst, "fsck", "--full", "--strict")
				if !tc.common {
					want := npObjects(t, indexPack(t, npGitPack(t, f.Bare, req), false, ""))
					if got := npObjects(t, dst); strings.Join(got, "\n") != strings.Join(want, "\n") {
						t.Fatalf("objects differ from git's:\nnative %d\n   git %d", len(got), len(want))
					}
					if !tc.includeTg {
						rl := npRevList(t, f.Bare, req)
						if got := npObjects(t, dst); strings.Join(got, "\n") != strings.Join(rl, "\n") {
							t.Fatalf("objects differ from rev-list --objects: %d vs %d", len(got), len(rl))
						}
					}
					return
				}
				for _, id := range npRevList(t, f.Bare, req) {
					git(t, dst, "cat-file", "-e", id)
				}
			})
		}
	}
}

// TestNativePackSizeNearGit: on a repacked repository the native pack is within
// 2% of what git pack-objects writes for the same request.
func TestNativePackSizeNearGit(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	req := gitproto.PackRequest{Wants: []string{f.Main, f.Topic}, OfsDelta: true}
	g := f.repo() // real git present: a ratio under 0.5 would fall back
	native, err := npWrite(g, req)
	if err != nil {
		t.Fatal(err)
	}
	ref := npGitPack(t, f.Bare, req)
	t.Logf("native %d bytes, git %d bytes", len(native), len(ref))
	if float64(len(native)) > float64(len(ref))*1.02 {
		t.Fatalf("native pack %d bytes is over 1.02 x git's %d", len(native), len(ref))
	}
}

// TestNativePackSpawnsNoGit: a native fetch starts no git process.
func TestNativePackSpawnsNoGit(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g, calls := npFake(t, f)
	for _, ig := range []bool{false, true} {
		pack, err := npWrite(g, gitproto.PackRequest{Wants: []string{f.Main, f.Topic}, OfsDelta: true, IncludeTag: ig})
		if err != nil {
			t.Fatal(err)
		}
		if string(pack) == npSentinel || !bytes.HasPrefix(pack, []byte("PACK")) {
			t.Fatalf("git wrote the pack (includeTag=%v): %q", ig, pack[:min(len(pack), 20)])
		}
		if c := calls(); c != "" {
			t.Fatalf("git was started (includeTag=%v): %q", ig, c)
		}
	}
}

// TestNativePackFallsBackToGit: every condition that must leave the pack to git
// does, and git then writes the first byte.
func TestNativePackFallsBackToGit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest
		// refused: git itself refuses, so nothing is written.
		refused bool
	}{
		{name: "NoNativePack", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			g.NoNativePack = true
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "NoNativeObjects", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			g.NoNativeObjects = true
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "alternates", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			alt := filepath.Join(t.TempDir(), "objects")
			if err := os.Mkdir(alt, 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(f.Bare, "objects", "info", "alternates"), alt+"\n")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "grafts", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			if err := os.MkdirAll(filepath.Join(f.Bare, "info"), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(f.Bare, "info", "grafts"), "")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "shallow", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			write(t, filepath.Join(f.Bare, "shallow"), f.Main+"\n")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "not-a-git-dir", refused: true, setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			g.Dir = t.TempDir()
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "grafts-not-provably-absent", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			// info/grafts cannot be looked up (ENOTDIR): not provably absent.
			if err := os.RemoveAll(filepath.Join(f.Bare, "info")); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(f.Bare, "info"), "a file")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "refs-unreadable-with-include-tag", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			npRepack(t, f)
			write(t, filepath.Join(f.Bare, "refs", "heads", "bad"), "not an object id\n")
			return gitproto.PackRequest{Wants: []string{f.Main}, IncludeTag: true}
		}},
		{name: "promisor-file", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			npRepack(t, f)
			m, err := filepath.Glob(filepath.Join(f.Bare, "objects", "pack", "*.pack"))
			if err != nil || len(m) == 0 {
				t.Fatalf("no pack: %v", err)
			}
			write(t, strings.TrimSuffix(m[0], ".pack")+".promisor", "")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "promisor-config", refused: true, setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			npRepack(t, f)
			git(t, f.Bare, "config", "remote.origin.promisor", "true")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "store-cannot-open", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			npRepack(t, f)
			// odb reads SHA-1 only: another object format cannot open.
			git(t, f.Bare, "config", "extensions.objectFormat", "sha256")
			return gitproto.PackRequest{Wants: []string{f.Main}}
		}},
		{name: "plan-refused-missing-object", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			npRepack(t, f)
			return gitproto.PackRequest{Wants: []string{strings.Repeat("ab", 20)}}
		}},
		{name: "low-reuse-with-git", setup: func(t *testing.T, f *fixture, g *gitproto.GitRepo) gitproto.PackRequest {
			return gitproto.PackRequest{Wants: []string{f.Main, f.Topic}} // loose objects: nothing to reuse
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			g, calls := npFake(t, f)
			if tc.name != "low-reuse-with-git" {
				// Repacked, so the native writer would otherwise succeed: only the
				// condition under test can send the pack to git.
				npRepack(t, f)
			}
			req := tc.setup(t, f, g)
			pack, err := npWrite(g, req)
			if tc.refused {
				if err == nil || len(pack) != 0 {
					t.Fatalf("want a refusal with no bytes, got err=%v, %d bytes", err, len(pack))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(pack) != npSentinel {
				t.Fatalf("git did not write the pack: %q", pack[:min(len(pack), 20)])
			}
			if !strings.Contains(calls(), "pack-objects") {
				t.Fatalf("git was not asked for pack-objects: %q", calls())
			}
		})
	}
}

// TestNativePackLowReuseWithoutGit: with no git binary to fall back to, a pack
// that reuses nothing is served natively and is valid.
func TestNativePackLowReuseWithoutGit(t *testing.T) {
	f := newFixture(t) // loose objects only
	g := f.repo()
	g.Git = noGit(t)
	req := gitproto.PackRequest{Wants: []string{f.Main, f.Topic}}
	pack, err := npWrite(g, req)
	if err != nil {
		t.Fatal(err)
	}
	dst := indexPack(t, pack, false, "")
	git(t, dst, "fsck", "--full", "--strict")
	if got, want := npObjects(t, dst), npRevList(t, f.Bare, req); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("objects: %d, rev-list: %d", len(got), len(want))
	}
}

// TestNativePackInvalidIDsGoToGit: an id that is not an object name is named by
// the git path, which writes nothing.
func TestNativePackInvalidIDsGoToGit(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g, calls := npFake(t, f)
	for _, req := range []gitproto.PackRequest{
		{Wants: []string{"nonsense"}},
		{Wants: []string{f.Main}, Common: []string{"-x"}},
	} {
		pack, err := npWrite(g, req)
		if err == nil || len(pack) != 0 {
			t.Fatalf("%+v: want an error and no bytes, got %v and %d bytes", req, err, len(pack))
		}
	}
	if c := calls(); c != "" {
		t.Fatalf("git was started for an invalid id: %q", c)
	}
}

// blockWriter blocks its first Write until released.
type blockWriter struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (b *blockWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.started); <-b.release })
	return len(p), nil
}

// TestMaxPackWritersBoundsByContext: with one writer slot taken, another pack
// waits only as long as its context lives, then gives that context's error and
// writes nothing; the slot is free again once the first writer ends.
func TestMaxPackWritersBoundsByContext(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g := f.repo()
	g.Git = noGit(t)
	g.MaxPackWriters = 1
	req := gitproto.PackRequest{Wants: []string{f.Main, f.Topic}, OfsDelta: true}

	bw := &blockWriter{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- g.WritePack(context.Background(), req, bw) }()
	select {
	case <-bw.started:
	case err := <-done:
		t.Fatalf("first pack ended early: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("first pack never wrote")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var b bytes.Buffer
	err := g.WritePack(ctx, req, &b)
	if !errors.Is(err, context.DeadlineExceeded) || b.Len() != 0 {
		t.Fatalf("second pack: want DeadlineExceeded and no bytes, got %v and %d bytes", err, b.Len())
	}

	close(bw.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := npWrite(g, req); err != nil {
		t.Fatalf("the slot was not released: %v", err)
	}
}

// TestNativePackConcurrent: many packs at once through the default slots are
// all valid (run with -race).
func TestNativePackConcurrent(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g := f.repo()
	g.Git = noGit(t)
	req := gitproto.PackRequest{Wants: []string{f.Main, f.Topic}, OfsDelta: true}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	var mu sync.Mutex
	var first []byte
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := npWrite(g, req)
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if first == nil {
				first = p
			} else if !bytes.Equal(first, p) {
				errs <- errors.New("two packs for one request differ")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// endedCtx reports Canceled from Err but has no Done channel, so that the code
// before the decision to fall back runs normally and only the check of the
// context at that decision sees the end.
type endedCtx struct{ context.Context }

func (endedCtx) Err() error { return context.Canceled }

// TestNativePackDeclinedUnderEndedContext: when the native writer declines and
// the caller's context has ended, that context's error is the answer; git is
// not started to fail the same way.
func TestNativePackDeclinedUnderEndedContext(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g, calls := npFake(t, f)
	g.NoNativeObjects = true // the native store declines
	var b bytes.Buffer
	err := npSafeWrite(endedCtx{context.Background()}, g, gitproto.PackRequest{Wants: []string{f.Main}}, &b)
	if !errors.Is(err, context.Canceled) || b.Len() != 0 {
		t.Fatalf("want Canceled and no bytes, got %v and %d bytes (git calls %q)", err, b.Len(), calls())
	}
}

// TestNativePackBadCommonIsGits: a have that is not an object name is not
// silently dropped by the native writer: git names it.
func TestNativePackBadCommonIsGits(t *testing.T) {
	f := newFixture(t)
	npRepack(t, f)
	g := f.repo()
	g.Git = noGit(t)
	pack, err := npWrite(g, gitproto.PackRequest{Wants: []string{f.Main}, Common: []string{"not-an-id"}})
	if err == nil || len(pack) != 0 {
		t.Fatalf("want an error and no bytes, got %v and %d bytes", err, len(pack))
	}
}
