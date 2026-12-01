package packfile

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func joinEntries(entries ...[]byte) []byte { return bytes.Join(entries, nil) }

func tent(mode, name string, id ID) []byte {
	return append([]byte(mode+" "+name+"\x00"), id[:]...)
}

func commitOf(tree ID, parents ...ID) []byte {
	ident := "A <a@b.c> 1700000000 +0000"
	s := "tree " + tree.String() + "\n"
	for _, p := range parents {
		s += "parent " + p.String() + "\n"
	}
	return []byte(s + "author " + ident + "\ncommitter " + ident + "\n\nm\n")
}

func TestCheckConnectivity(t *testing.T) {
	blob := []byte("content")
	idBlob := blobID(blob)
	tree := joinEntries(tent("100644", "f", idBlob))
	idTree := hashObject(Tree, tree)
	commit := commitOf(idTree)
	idCommit := hashObject(Commit, commit)

	full := mustIndex(t, buildPack(pobj{typ: 3, data: blob}, pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit}), nil, Limits{})
	ctx := context.Background()
	if err := CheckConnectivity(ctx, full, nil, []Tip{{ID: idCommit, Want: Commit}}); err != nil {
		t.Fatalf("complete pack: %v", err)
	}
	if err := CheckConnectivity(ctx, full, nil, nil); err != nil {
		t.Fatalf("no tips: %v", err)
	}

	// A push of a commit whose tree and blob are already in the store.
	st := mapStore{}
	st.add(Blob, blob)
	st.add(Tree, tree)
	only := mustIndex(t, buildPack(pobj{typ: 1, data: commit}), nil, Limits{})
	if err := CheckConnectivity(ctx, only, st, []Tip{{ID: idCommit, Want: Commit}}); err != nil {
		t.Fatalf("closure in the store: %v", err)
	}
	// The same push against an empty store, or no store: not connected.
	for name, s := range map[string]Store{"empty store": mapStore{}, "nil store": nil} {
		if err := CheckConnectivity(ctx, only, s, nil); !errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), idTree.String()) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Missing blob, deeper: the tree is present, its blob is not.
	noBlob := mustIndex(t, buildPack(pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit}), nil, Limits{})
	if err := CheckConnectivity(ctx, noBlob, mapStore{}, nil); !errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), idBlob.String()) {
		t.Errorf("missing blob: %v", err)
	}
	// A parent that is in the store, and one that is not.
	other := commitOf(idTree, idCommit)
	child := mustIndex(t, buildPack(pobj{typ: 1, data: other}), nil, Limits{})
	st.add(Commit, commit)
	if err := CheckConnectivity(ctx, child, st, []Tip{{ID: hashObject(Commit, other), Want: Commit}}); err != nil {
		t.Errorf("parent in store: %v", err)
	}
	if err := CheckConnectivity(ctx, child, mapStore{}, nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("parent missing: %v", err)
	}

	// Tips: absent, wrong type, in the store only.
	if err := CheckConnectivity(ctx, full, nil, []Tip{{ID: blobID([]byte("nope")), Want: Commit}}); !errors.Is(err, ErrNotConnected) {
		t.Errorf("absent tip: %v", err)
	}
	if err := CheckConnectivity(ctx, full, nil, []Tip{{ID: idTree, Want: Commit}}); !errors.Is(err, ErrCorrupt) {
		t.Errorf("tree as a branch tip: %v", err)
	}
	if err := CheckConnectivity(ctx, full, nil, []Tip{{ID: idTree}}); err != nil {
		t.Errorf("tip of any type: %v", err)
	}
	if err := CheckConnectivity(ctx, only, st, []Tip{{ID: idBlob, Want: Blob}}); err != nil {
		t.Errorf("tip in the store: %v", err)
	}

	// A link whose target has the wrong type: a directory entry naming a blob,
	// a commit whose tree is a blob.
	wrongDir := joinEntries(tent("40000", "d", idBlob))
	p := mustIndex(t, buildPack(pobj{typ: 3, data: blob}, pobj{typ: 2, data: wrongDir}), nil, Limits{})
	if err := CheckConnectivity(ctx, p, nil, nil); !errors.Is(err, ErrCorrupt) {
		t.Errorf("directory entry naming a blob: %v", err)
	}
	p = mustIndex(t, buildPack(pobj{typ: 3, data: blob}, pobj{typ: 1, data: commitOf(idBlob)}), nil, Limits{})
	if err := CheckConnectivity(ctx, p, nil, nil); !errors.Is(err, ErrCorrupt) {
		t.Errorf("commit whose tree is a blob: %v", err)
	}
	// A gitlink names a commit of another repository: not a link.
	sub := mustIndex(t, buildPack(pobj{typ: 2, data: joinEntries(tent("160000", "mod", idCommit))}), nil, Limits{})
	if err := CheckConnectivity(ctx, sub, nil, nil); err != nil {
		t.Errorf("gitlink: %v", err)
	}

	// A store error is returned, not read as "absent".
	if err := CheckConnectivity(ctx, only, failStore{}, nil); err == nil || errors.Is(err, ErrNotConnected) {
		t.Errorf("store failure: %v", err)
	}
	// A cancelled context stops a long check.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := CheckConnectivity(cctx, full, nil, []Tip{{ID: idCommit}}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	// Each of the two loops looks at the context on its own: tips alone (a
	// pack with no link), then links alone (no tip).
	lone := mustIndex(t, buildPack(pobj{typ: 3, data: blob}), nil, Limits{})
	if err := CheckConnectivity(cctx, lone, nil, []Tip{{ID: idBlob}}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled, tips only: %v", err)
	}
	if err := CheckConnectivity(cctx, full, nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled, links only: %v", err)
	}
	// Each distinct link target is asked of the store once; a tip is asked once
	// each, and its answer is not kept (two tips and a target met twice: 2 + 1).
	counting := &typeCountStore{mapStore: st}
	two := mustIndex(t, buildPack(
		pobj{typ: 2, data: joinEntries(tent("100644", "a", idBlob), tent("100644", "b", idBlob))}), nil, Limits{})
	if err := CheckConnectivity(ctx, two, counting, []Tip{{ID: idBlob}, {ID: idBlob}}); err != nil || counting.n != 3 {
		t.Errorf("lookups = %d, err %v", counting.n, err)
	}
}

func TestCheckReferenced(t *testing.T) {
	ctx := context.Background()
	blob := []byte("content")
	idBlob := blobID(blob)
	tree := joinEntries(tent("100644", "f", idBlob))
	idTree := hashObject(Tree, tree)
	commit := commitOf(idTree)
	idCommit := hashObject(Commit, commit)
	junk := []byte("ballast nobody refers to")

	full := mustIndex(t, buildPack(pobj{typ: 3, data: blob}, pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit}), nil, Limits{})
	if err := CheckReferenced(ctx, full, []Tip{{ID: idCommit}}); err != nil {
		t.Fatalf("everything reachable: %v", err)
	}
	// A tip that is a tree reaches the tree and its blob, but not the commit.
	if err := CheckReferenced(ctx, full, []Tip{{ID: idTree}}); !errors.Is(err, ErrUnreferenced) || !strings.Contains(err.Error(), idCommit.String()) {
		t.Errorf("commit unreferenced: %v", err)
	}
	if err := CheckReferenced(ctx, full, nil); !errors.Is(err, ErrUnreferenced) {
		t.Errorf("no tips: %v", err)
	}
	ballast := mustIndex(t, buildPack(pobj{typ: 3, data: blob}, pobj{typ: 2, data: tree}, pobj{typ: 1, data: commit}, pobj{typ: 3, data: junk}), nil, Limits{})
	if err := CheckReferenced(ctx, ballast, []Tip{{ID: idCommit}}); !errors.Is(err, ErrUnreferenced) || !strings.Contains(err.Error(), blobID(junk).String()) {
		t.Errorf("ballast: %v", err)
	}
	// An empty pack (a delete-only push or a no-op) is fine.
	if err := CheckReferenced(ctx, mustIndex(t, buildPack(), nil, Limits{}), nil); err != nil {
		t.Errorf("empty pack: %v", err)
	}
	// A completed thin pack: the appended base is not ballast.
	st := mapStore{}
	base := []byte("a base the client assumes we have")
	id := st.add(Blob, base)
	edited := []byte("a base the client assumes we have, edited")
	thin := mustIndex(t, buildPack(pobj{typ: typeRefDelta, ref: id, data: insertDelta(len(base), edited)}), st, Limits{})
	if len(thin.Bases) != 1 || thin.Bases[0] != id {
		t.Fatalf("Bases = %v", thin.Bases)
	}
	if err := CheckReferenced(ctx, thin, []Tip{{ID: blobID(edited)}}); err != nil {
		t.Errorf("thin pack: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := CheckReferenced(cctx, full, []Tip{{ID: idCommit}}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

type failStore struct{}

func (failStore) Type(context.Context, ID) (Type, bool, error) {
	return 0, false, errors.New("disk on fire")
}
func (failStore) Read(context.Context, ID, int) (Type, []byte, error) {
	return 0, nil, errors.New("disk on fire")
}

type typeCountStore struct {
	mapStore
	n int
}

func (c *typeCountStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	c.n++
	return c.mapStore.Type(ctx, id)
}
