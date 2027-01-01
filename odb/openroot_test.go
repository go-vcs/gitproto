package odb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

func mustOpenRoot(t testing.TB, dir string, l Limits) (*Store, *os.Root) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	s, err := OpenRoot(root, l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, root
}

// OpenRoot and Open answer alike on the oracle repositories, loose and packed.
func TestOpenRootEquivalentToOpen(t *testing.T) {
	repo := newRepo(t, 40)
	check := func(t *testing.T) {
		objs := allObjects(t, repo)
		byPath := mustOpen(t, objDir(repo), Limits{})
		byRoot, _ := mustOpenRoot(t, objDir(repo), Limits{})
		compareAll(t, byPath, objs)
		compareAll(t, byRoot, objs)
		if a, b := len(byPath.packs.Load().list), len(byRoot.packs.Load().list); a != b {
			t.Fatalf("Open holds %d packs, OpenRoot %d", a, b)
		}
		absent := packfile.ID{0xde, 0xad}
		for _, s := range []*Store{byPath, byRoot} {
			if _, _, err := s.Read(context.Background(), absent, 10); !errors.Is(err, packfile.ErrNotFound) {
				t.Fatalf("absent object: %v", err)
			}
		}
	}
	t.Run("loose", check)
	git(t, repo, "repack", "-adf", "--depth=50", "--window=100")
	t.Run("packed", check)
}

func TestOpenRootArgumentsAndOwnership(t *testing.T) {
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a nil root panicked: %v", r)
			}
		}()
		if _, err := OpenRoot(nil, Limits{}); err == nil {
			t.Error("a nil root was accepted")
		}
	}()
	dir := newObjects(t)
	closed, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a closed root panicked: %v", r)
			}
		}()
		if s, err := OpenRoot(closed, Limits{}); err == nil {
			s.Close()
			t.Error("a closed root was accepted")
		}
	}()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := OpenRoot(root, Limits{MaxIdxBytes: -1}); err == nil {
		t.Error("invalid limits were accepted")
	}
	// The store owns its own handle: closing the store leaves the caller's usable,
	// and closing the caller's first leaves the store working.
	body := []byte("held")
	id := oid(packfile.Blob, body)
	writeLoose(t, dir, id, looseRaw("blob", body))
	s1, err := OpenRoot(root, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := OpenRoot(root, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat("."); err != nil {
		t.Fatalf("the caller's root was closed with the store: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, data, err := s2.Read(context.Background(), id, 100); err != nil || string(data) != "held" {
		t.Fatalf("read after the caller closed its root: %q %v", data, err)
	}
}

// OpenRoot reads no config: objectFormat is the caller's to validate, and Open
// does it for its path.
func TestOpenRootDoesNotReadConfig(t *testing.T) {
	dir := newObjects(t)
	cfg := filepath.Join(filepath.Dir(dir), "config")
	if err := os.WriteFile(cfg, []byte("[extensions]\n\tobjectFormat = sha256\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(dir, Limits{}); err == nil {
		s.Close()
		t.Fatal("Open accepted sha256")
	} else if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Open: %v", err)
	}
	mustOpenRoot(t, dir, Limits{})
}

// Alternates are refused through OpenRoot as through Open.
func TestOpenRootRefusesAlternates(t *testing.T) {
	dir := newObjects(t)
	if err := os.MkdirAll(filepath.Join(dir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "info", "alternates"), []byte("# c\n"+filepath.Join(dir, "info")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if s, err := OpenRoot(root, Limits{}); err == nil {
		s.Close()
		t.Fatal("alternates accepted")
	} else if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
}
