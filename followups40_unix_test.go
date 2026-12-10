//go:build unix

package gitproto

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A permission error on a loose ref keeps its errno: it is reported as unreadable,
// never as "not a regular file".
func TestRefPermissionErrorKeepsItsErrno(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 file")
	}
	g := layout(t, map[string]string{"refs/heads/main": oidA + "\n"})
	p := filepath.Join(g.Dir, "refs", "heads", "main")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p, 0o644)
	_, err := native(t, NewGitRepo(openRepo(t, g.Dir)))
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("want fs.ErrPermission, got %v", err)
	}
	if strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a permission error called non-regular: %v", err)
	}
}

// Many small directories whose total exceeds the budget are refused, though each
// directory is far under the per-directory bound.
func TestLooseWalkTotalEntryBudget(t *testing.T) {
	old := maxRefCount
	defer func() { maxRefCount = old }()
	files := map[string]string{"refs/heads/main": oidA + "\n"}
	g := layout(t, files)
	for i := range 6 {
		if err := os.MkdirAll(filepath.Join(g.Dir, "refs", "tags", string(rune('a'+i))), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// refs/heads, refs/tags and six empty directories: 8 directories.
	maxRefCount = 7
	var eb *errRefBound
	if _, err := native(t, NewGitRepo(openRepo(t, g.Dir))); !errors.As(err, &eb) {
		t.Fatalf("over the total budget: %v", err)
	}
	maxRefCount = 8
	if _, err := native(t, NewGitRepo(openRepo(t, g.Dir))); err != nil {
		t.Fatalf("at the total budget: %v", err)
	}
}

// A FIFO at objects/info/alternates is refused before pack-objects starts.
func TestWritePackRefusesNonRegularAlternates(t *testing.T) {
	g := layout(t, nil)
	info := filepath.Join(g.Dir, "objects", "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(info, "alternates"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- NewGitRepo(openRepo(t, g.Dir)).WritePack(context.Background(), PackRequest{Wants: []string{oidA}}, io.Discard)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("WritePack hangs on a FIFO alternates")
	}
}
