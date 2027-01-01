package odb

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// absentOps are the calls that can declare an object absent. Each reports
// whether the object was found.
var absentOps = []struct {
	name string
	ask  func(s *Store, id packfile.ID) (bool, error)
}{
	{"Type", func(s *Store, id packfile.ID) (bool, error) {
		_, ok, err := s.Type(context.Background(), id)
		return ok, err
	}},
	{"Read", func(s *Store, id packfile.ID) (bool, error) {
		_, _, err := s.Read(context.Background(), id, 1<<10)
		if errors.Is(err, packfile.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}},
	{"Locate", func(s *Store, id packfile.ID) (bool, error) {
		e, err := s.Locate(context.Background(), id)
		if errors.Is(err, packfile.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, e.Close()
	}},
}

// writeAlternates makes dir's alternates file hold text.
func writeAlternates(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "info", "alternates"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An alternate added after the store opened may hold any object the store does
// not: the store refuses to call one absent, as Open refuses the repository. An
// object it holds is still answered.
func TestAlternateAddedAfterOpenIsNotAnAbsence(t *testing.T) {
	for _, op := range absentOps {
		t.Run(op.name, func(t *testing.T) {
			dir, other := newObjects(t), newObjects(t)
			body := []byte("only in the alternate")
			id := oid(packfile.Blob, body)
			writeLoose(t, other, id, looseRaw("blob", body))
			own := []byte("in the repository itself")
			ownID := oid(packfile.Blob, own)
			writeLoose(t, dir, ownID, looseRaw("blob", own))
			s := mustOpen(t, dir, Limits{})

			if ok, err := op.ask(s, id); ok || err != nil {
				t.Fatalf("no alternate: found %v, %v; want absent", ok, err)
			}
			writeAlternates(t, dir, "# "+other+"\n")
			if ok, err := op.ask(s, id); ok || err != nil {
				t.Fatalf("an alternates file with no entry: found %v, %v; want absent", ok, err)
			}
			writeAlternates(t, dir, other+"\n")
			if ok, err := op.ask(s, id); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("alternate added after Open: found %v, %v; want ErrUnsupported", ok, err)
			}
			if ok, err := op.ask(s, ownID); !ok || err != nil {
				t.Fatalf("an object of the repository: found %v, %v", ok, err)
			}
		})
	}
}

// A pushed pack whose delta base is only in the late alternate is refused as
// unsupported, not as a pack with a missing base.
func TestIndexOverALateAlternate(t *testing.T) {
	dir, other := newObjects(t), newObjects(t)
	base := []byte("the base is only in the alternate")
	baseID := oid(packfile.Blob, base)
	writeLoose(t, other, baseID, looseRaw("blob", base))
	p := newPB()
	p.ref(packfile.Blob, baseID, len(base), []byte("the delta result, over a base in the alternate"))
	s := mustOpen(t, dir, Limits{})
	index := func() error {
		_, err := packfile.Index(context.Background(), bytes.NewReader(p.bytes()), t.TempDir(), s, packfile.Limits{})
		return err
	}

	if err := index(); !errors.Is(err, packfile.ErrMissingBase) || errors.Is(err, ErrUnsupported) {
		t.Fatalf("no alternate: %v; want ErrMissingBase", err)
	}
	writeAlternates(t, dir, other+"\n")
	if err := index(); !errors.Is(err, ErrUnsupported) || errors.Is(err, packfile.ErrMissingBase) {
		t.Fatalf("alternate added after Open: %v; want ErrUnsupported", err)
	}
}

// The alternate can also arrive while the lookup runs.
func TestAlternateAddedDuringALookupIsNotAnAbsence(t *testing.T) {
	for _, op := range absentOps {
		t.Run(op.name, func(t *testing.T) {
			dir, other := newObjects(t), newObjects(t)
			s := mustOpen(t, dir, Limits{})
			old := afterMiss
			t.Cleanup(func() { afterMiss = old })
			afterMiss = func() { writeAlternates(t, dir, other+"\n") }
			if ok, err := op.ask(s, oid(packfile.Blob, []byte("nowhere"))); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("found %v, %v; want ErrUnsupported", ok, err)
			}
		})
	}
}
