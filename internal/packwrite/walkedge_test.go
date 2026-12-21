package packwrite

import (
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// history puts commits on one empty tree: each is (name, time, parents).
type history struct {
	f    *fake
	tree packfile.ID
	ids  map[string]packfile.ID
}

func newHistory() *history {
	f := newFake()
	return &history{f: f, tree: f.put(packfile.Tree, treeBody()), ids: map[string]packfile.ID{}}
}

func (h *history) commit(name string, when int, parents ...string) packfile.ID {
	var ps []packfile.ID
	for _, p := range parents {
		ps = append(ps, h.ids[p])
	}
	body := append(commitBody(h.tree, when, ps...), name...)
	id := h.f.put(packfile.Commit, body)
	h.ids[name] = id
	return id
}

// TestWalkMarksAHeldCommitOnce: two of the client's commits share a parent P,
// which is queued when the second is popped. Marking P again must not count it
// out of the queue a second time: the walk would take the queue for the
// client's alone, stop after slop commits of P's long history, and never reach
// the old wanted commit W.
func TestWalkMarksAHeldCommitOnce(t *testing.T) {
	h := newHistory()
	prev := ""
	for i := 0; i <= 3*slop; i++ {
		name := "p" + string(rune('a'+i))
		if prev == "" {
			h.commit(name, 800+i)
		} else {
			h.commit(name, 800+i, prev)
		}
		prev = name
	}
	h.commit("P", 900, prev)
	h1 := h.commit("H1", 1000, "P")
	h2 := h.commit("H2", 990, "P")
	w := h.commit("W", 10)
	p := newPlan(t, h.f, Request{Want: []packfile.ID{w}, Have: []packfile.ID{h1, h2}, Limits: noLimit()})
	defer p.Close()
	if !inPlan(p, w) {
		t.Fatalf("the wanted commit W is not in the plan: the walk stopped before it")
	}
	for _, n := range []string{"P", "H1", "H2", "pa"} {
		if inPlan(p, h.ids[n]) {
			t.Errorf("the client's commit %s is in the plan", n)
		}
	}
}

// TestWalkMarksWhatIsAlreadyPopped: W's parent C, and C's parent D, are popped
// as wanted before the client's H, a child of C, shows that the client has C,
// hence D and what is below it.
func TestWalkMarksWhatIsAlreadyPopped(t *testing.T) {
	h := newHistory()
	h.commit("E", 800)
	h.commit("D", 940, "E")
	h.commit("C", 950, "D")
	w := h.commit("W", 1000, "C")
	have := h.commit("H", 900, "C")
	p := newPlan(t, h.f, Request{Want: []packfile.ID{w}, Have: []packfile.ID{have}, Limits: noLimit()})
	defer p.Close()
	if !inPlan(p, w) {
		t.Fatalf("W is not in the plan")
	}
	for _, n := range []string{"C", "D", "E", "H"} {
		if inPlan(p, h.ids[n]) {
			t.Errorf("commit %s, which the client has through H, is in the plan", n)
		}
	}
}

// TestHaveNotFoundIsIgnored: a have the source says it does not have is
// ignored, whatever type it answers with.
func TestHaveNotFoundIsIgnored(t *testing.T) {
	f := newFake()
	x := f.put(packfile.Blob, []byte("x\n"))
	w := f.commitOf([]packfile.ID{x})
	c := &chaos{fake: f, fixType: func(id packfile.ID, ty packfile.Type, ok bool) (packfile.Type, bool) {
		if id == x {
			return packfile.Blob, false
		}
		return ty, ok
	}}
	p := newPlan(t, c, Request{Want: []packfile.ID{w}, Have: []packfile.ID{x}, Limits: noLimit()})
	defer p.Close()
	if !inPlan(p, x) {
		t.Errorf("blob X is not in the plan: a have that was not found was taken as the client's")
	}
}

// TestHaveTreeThatReadsAsABlob: Type calls the have a tree, Read a blob whose
// bytes happen to parse as a tree. What it would name is not the client's.
func TestHaveTreeThatReadsAsABlob(t *testing.T) {
	f := newFake()
	x := f.put(packfile.Blob, []byte("x\n"))
	posing := f.put(packfile.Blob, treeBody(ent{"f", x}))
	w := f.commitOf([]packfile.ID{x})
	c := &chaos{fake: f, fixType: func(id packfile.ID, ty packfile.Type, ok bool) (packfile.Type, bool) {
		if id == posing {
			return packfile.Tree, true
		}
		return ty, ok
	}}
	p := newPlan(t, c, Request{Want: []packfile.ID{w}, Have: []packfile.ID{posing}, Limits: noLimit()})
	defer p.Close()
	if !inPlan(p, x) {
		t.Errorf("blob X is not in the plan: a blob read as a tree marked what it seemed to name")
	}
}
