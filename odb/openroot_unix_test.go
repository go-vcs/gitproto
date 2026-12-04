//go:build unix

package odb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// The path of the objects directory is renamed away and a symlink to another
// repository takes its place AFTER OpenRoot: every read, including the rescans
// a miss triggers, still comes from the held directory.
func TestOpenRootSurvivesPathSwap(t *testing.T) {
	base := t.TempDir()
	mk := func(name string) string {
		d := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Join(d, "pack"), 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	a, b := mk("a"), mk("b")
	bodyA, bodyB := []byte("object of A"), []byte("object of B")
	idA, idB := oid(packfile.Blob, bodyA), oid(packfile.Blob, bodyB)
	writeLoose(t, a, idA, looseRaw("blob", bodyA))
	writeLoose(t, b, idB, looseRaw("blob", bodyB))
	packB, idPackB := blobPack("packed in B")
	packB.install(t, b)
	packA, idPackA := blobPack("packed in A after the swap")

	root, err := os.OpenRoot(a)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	s, err := OpenRoot(root, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	moved := filepath.Join(base, "a.moved")
	if err := os.Rename(a, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, a); err != nil {
		t.Skipf("symlink: %v", err)
	}
	ctx := context.Background()
	if _, data, err := s.Read(ctx, idA, 100); err != nil || string(data) != string(bodyA) {
		t.Fatalf("A's loose object after the swap: %q %v", data, err)
	}
	// B's objects are only reachable through the path, which the store must
	// not follow: a loose miss and a pack miss (which rescans objects/pack).
	for _, id := range []packfile.ID{idB, idPackB} {
		if _, _, err := s.Read(ctx, id, 100); !errors.Is(err, packfile.ErrNotFound) {
			t.Fatalf("object %s of the other repository: %v, want not found", id, err)
		}
	}
	// A pack installed in the moved directory is found by a rescan.
	packA.install(t, moved)
	if _, _, err := s.Read(ctx, idPackA, 100); err != nil {
		t.Fatalf("pack added to the held directory: %v", err)
	}
}

// The refusals Open makes for hostile directory contents hold through OpenRoot.
func TestOpenRootFifoNeverBlocks(t *testing.T) {
	good, _ := blobPack("good")
	for _, c := range []string{"pack", "idx", "packdir", "packdirlink"} {
		dir := newObjects(t)
		switch c {
		case "packdir":
			os.Remove(filepath.Join(dir, "pack"))
			mkfifo(t, filepath.Join(dir, "pack"))
		case "packdirlink":
			os.Remove(filepath.Join(dir, "pack"))
			mkfifo(t, filepath.Join(dir, "fifo"))
			if err := os.Symlink("fifo", filepath.Join(dir, "pack")); err != nil {
				t.Skipf("symlink: %v", err)
			}
		case "pack":
			mkfifo(t, filepath.Join(dir, "pack", "pack-f.pack"))
			os.WriteFile(filepath.Join(dir, "pack", "pack-f.idx"), make([]byte, 64), 0o644)
		case "idx":
			good.install(t, dir)
			fs, _ := filepath.Glob(filepath.Join(dir, "pack", "*.idx"))
			os.Remove(fs[0])
			mkfifo(t, fs[0])
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		within(t, "OpenRoot with a FIFO as "+c, 10*time.Second, func() {
			s, err := OpenRoot(root, Limits{})
			if err == nil {
				s.Close()
				t.Errorf("a FIFO as %s was accepted", c)
			}
		})
		root.Close()
	}
}

func TestOpenRootSymlinksAreRefused(t *testing.T) {
	// A symlinked pack.
	src := newObjects(t)
	p, _ := blobPack("linked pack")
	p.install(t, src)
	dir := newObjects(t)
	for _, f := range packFiles(t, src) {
		if err := os.Symlink(f, filepath.Join(dir, "pack", filepath.Base(f))); err != nil {
			t.Skipf("symlink: %v", err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if s, err := OpenRoot(root, Limits{}); err == nil {
		s.Close()
		t.Error("symlinked pack accepted")
	}

	// A symlinked loose file is refused at read time.
	body := []byte("outside the objects directory")
	id := oid(packfile.Blob, body)
	out := newObjects(t)
	writeLoose(t, out, id, looseRaw("blob", body))
	dir2 := newObjects(t)
	h := id.String()
	os.MkdirAll(filepath.Join(dir2, h[:2]), 0o755)
	if err := os.Symlink(filepath.Join(out, h[:2], h[2:]), filepath.Join(dir2, h[:2], h[2:])); err != nil {
		t.Skipf("symlink: %v", err)
	}
	s, _ := mustOpenRoot(t, dir2, Limits{})
	if _, _, err := s.Read(context.Background(), id, 100); err == nil {
		t.Error("symlinked loose file read")
	}
}
