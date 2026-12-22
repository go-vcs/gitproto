//go:build linux || darwin || freebsd || netbsd || openbsd

package gitproto_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
)

// A FIFO at objects/info/commit-graph, or at packed-refs, must not stall the
// pack: the graph cache holds its mutex while it reads them.
func TestFIFOWhereTheGraphIsDoesNotStallThePack(t *testing.T) {
	for _, name := range []string{filepath.Join("objects", "info", "commit-graph"), "packed-refs"} {
		f, graph, _ := graphFixture(t)
		p := filepath.Join(f.Bare, name)
		if name == "packed-refs" {
			p = filepath.Join(f.Bare, name)
			os.Remove(p)
		} else {
			os.Remove(graph)
		}
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			g := f.repo()
			g.Git = noGit(t)
			_, err := npWrite(g, gitproto.PackRequest{Wants: []string{f.Main}, OfsDelta: true})
			done <- err
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			if w, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				w.Close()
			}
			<-done
			t.Errorf("%s: the pack waited for a writer on a FIFO", name)
		}
	}
}
