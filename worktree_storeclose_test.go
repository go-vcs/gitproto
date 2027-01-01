package gitproto_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-vcs/gitproto"
	"github.com/go-vcs/gitproto/objects"
	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/repo"
)

// The object store of a repository is closed before its submodules are checked:
// a store keeps its pack indexes and a cache of delta bases in memory, and
// submodules nest, so stores left open would add up level by level.
func TestWorktreeClosesItsStoreBeforeTheSubmodules(t *testing.T) {
	dir := sharedModuleRepo(t, 2, 16)
	var stores []*odb.Store
	gitproto.SeamIdxBytes(t, func(s *odb.Store) int64 {
		if len(stores) == 0 || stores[len(stores)-1] != s {
			stores = append(stores, s)
		}
		return s.IdxBytes()
	})
	checked := 0
	gitproto.SeamOpenRepo(t, func(p string, o repo.Options) (*repo.Repository, error) {
		if len(stores) == 0 {
			t.Error("a submodule was opened before any object store")
		}
		for i, s := range stores {
			if _, _, err := s.Type(context.Background(), objects.ID{}); !errors.Is(err, odb.ErrClosed) {
				t.Errorf("store %d while a submodule is opened: %v, want %v", i, err, odb.ErrClosed)
			}
			checked++
		}
		return repo.Open(p, o)
	})
	st, err := wtCheck(t, dir, gitproto.WorktreeOptions{})
	if err != nil || !st.Clean() {
		t.Fatalf("the repository is not clean: %v %+v", err, st)
	}
	if len(stores) != 3 || checked == 0 {
		t.Fatalf("saw %d stores and %d checks, want 3 stores and some checks", len(stores), checked)
	}
}
