package packwrite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

// Bomb tests run in a child process of this test binary under GOMEMLIMIT and,
// on Linux, RLIMIT_AS (bomb_linux_test.go): a refusal that needed the memory
// it was meant to protect would be killed or fail to allocate there, instead
// of passing against the host's whole memory. Same scheme as packfile/bomb_test.go.
const bombChild = "GITPROTO_BOMB_CHILD"

func inBombChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv("GITPROTO_BOMB_INPROCESS") == "1" {
		return true
	}
	if os.Getenv(bombChild) == "1" {
		limitAddressSpace(t)
		return true
	}
	t.Parallel()
	out, err := bombChildCmd(t).CombinedOutput()
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
		t.Fatalf("child did not run the test:\n%s", out)
	}
	return false
}

// A bomb refuses or finishes in a second; a child that outlives this loops.
const bombChildTimeout = 5 * time.Minute

func bombChildCmd(t *testing.T) *exec.Cmd {
	t.Helper()
	timeout := bombChildTimeout
	if d, ok := t.Deadline(); ok && time.Until(d) < timeout {
		timeout = max(time.Until(d), time.Second)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0],
		"-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v", "-test.timeout="+timeout.String())
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(), bombChild+"=1", "GOMEMLIMIT=192MiB")
	return cmd
}

// A chain of 600 stored deltas, in a real pack: the plan cuts it every 50
// links (the client resolves it with bounded work and memory), and what is
// written is a pack gitproto's own indexer accepts.
func TestBombDeepDeltaChainReal(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	const n = 600
	repo, objects := bareRepo(t)
	_ = repo
	p := newPB()
	var prev []byte
	var blobs []packfile.ID
	for i := 0; i <= n; i++ {
		cur := []byte(fmt.Sprintf("blob %d of a very deep chain, with some padding to be a little longer\n", i))
		if i == 0 {
			p.base(packfile.Blob, cur)
		} else {
			p.ref(packfile.Blob, blobs[i-1], len(prev), cur)
		}
		blobs = append(blobs, p.last())
		prev = cur
	}
	es := make([]ent, len(blobs))
	for i, b := range blobs {
		es[i] = ent{fmt.Sprintf("f%08d", i), b}
	}
	tb := treeBody(es...)
	tree := oid(packfile.Tree, tb)
	p.base(packfile.Tree, tb)
	cb := commitBody(tree, 1700000000)
	commit := oid(packfile.Commit, cb)
	p.base(packfile.Commit, cb)
	p.install(t, objects, nil)

	// a store that bounds chains below this one refuses the plan, whole
	// (the store's own bound is 4095; locating each entry walks its chain, so
	// a real 10000-deep chain costs minutes and is left to the fake below)
	shallow, err := odb.Open(objects, odb.Limits{MaxDeltaDepth: 500})
	if err != nil {
		t.Fatal(err)
	}
	defer shallow.Close()
	_, err = NewPlan(context.Background(), shallow, Request{Want: []packfile.ID{commit}, Limits: noLimit()})
	if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("a chain deeper than the store allows: got %v", err)
	}
	store := openStore(t, objects)
	pack, st := build(t, store, Request{Want: []packfile.ID{commit}, OfsDelta: true})
	wholes := n + 1 - st.ReusedDelta
	if wholes < n/51 || wholes > n/50+2 {
		t.Errorf("%d whole blobs among %d, want one per 50 links: %+v", wholes, n+1, st)
	}
	roundTrip(t, pack, nil)
}

// The same chain behind a fake Source: no pack to build, so it is cheap to
// raise, and the default depth cap must still hold.
func TestBombDeepDeltaChainFake(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	const n = 20000
	f, c := chainFake(n)
	lim := noLimit()
	lim.MaxObjectBytes = 4 << 20
	pl, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, OfsDelta: true, Limits: lim})
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	st := pl.Stats()
	wholes := n + 1 - st.ReusedDelta
	if wholes < n/51 || wholes > n/50+2 {
		t.Errorf("%d whole blobs among %d: %+v", wholes, n+1, st)
	}
}

// A tree of a million entries is refused by the object-size bound before it is
// read, and not parsed.
func TestBombHugeTree(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	f := newFake()
	b := f.put(packfile.Blob, []byte("x"))
	es := make([]ent, 1_000_000)
	for i := range es {
		es[i] = ent{fmt.Sprintf("f%08d", i), b}
	}
	tb := treeBody(es...)
	tree := oid(packfile.Tree, tb)
	f.objs[tree] = &fobj{typ: packfile.Tree, data: tb}
	c := f.put(packfile.Commit, commitBody(tree, 1700000000))
	_, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Limits: noLimit()})
	if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("got %v, want a refusal for a limit", err)
	}
}

// One object over MaxObjects is refused, and the walk stops at the bound.
func TestBombMaxObjectsPlusOne(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	const n = 200_000
	f := newFake()
	bs := make([]packfile.ID, n)
	for i := range bs {
		bs[i] = f.put(packfile.Blob, []byte(fmt.Sprint("blob ", i)))
	}
	c := f.commitOf(bs)
	lim := noLimit()
	lim.MaxObjects = n + 1 // n blobs, one tree and one commit: one too many
	lim.MaxObjectBytes = 64 << 20
	_, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Limits: lim})
	if !errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("MaxObjects n+1 for n+2 objects: got %v", err)
	}
	lim.MaxObjects = n + 2
	p, err := NewPlan(context.Background(), f, Request{Want: []packfile.ID{c}, Limits: lim})
	if err != nil {
		t.Fatalf("exactly MaxObjects: %v", err)
	}
	p.Close()
}
