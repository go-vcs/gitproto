package packfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
)

// These tests drive the walk without CheckReachable in front of it: the link
// check that runs first refuses most malformed objects, so the walk's own
// refusals, which cover the objects of the store, do not show through it.

func newReach(ctx context.Context, res *Result, st Store) *reach {
	return &reach{
		ctx: ctx, res: res, st: st,
		b:       &budget{maxInfl: 1 << 30, maxLive: 1 << 30},
		commits: map[ID]*commitNode{},
		trees:   map[ID]uint8{},
		blobs:   map[ID]struct{}{},
		types:   map[ID]Type{},
		report:  &ReachReport{},
	}
}

// The deadline is looked at one step in 1024, so a small walk only ever looks
// at its first step. Here the look falls on each step in turn.
func TestReachableDeadlineAtEveryStep(t *testing.T) {
	s := faultScenario()
	res := mustIndex(t, s.pack(), s.store, Limits{})
	defer func() { res.ix.hooks = nil }()
	for _, mode := range []ReachMode{ReachFull, ReachIncremental} {
		o := ReachOptions{Mode: mode}
		r := newReach(t.Context(), res, s.store)
		// A walk that does not end is stopped here, not by the test's timeout.
		res.ix.hooks = &testHooks{alive: func() error {
			if r.ticks > 1000 {
				return fmt.Errorf("still walking after %d steps", r.ticks)
			}
			return nil
		}}
		if err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("the walk panicked with %v", p)
				}
			}()
			return r.run(s.refValues(), s.tips, o, &ReachReport{})
		}(); err != nil {
			t.Fatalf("%v: %v", mode, err)
		}
		steps := r.ticks
		if steps < 20 || steps > 1000 {
			t.Fatalf("%v: %d steps", mode, steps)
		}
		for n := 1; n <= steps; n++ {
			r := newReach(t.Context(), res, s.store)
			r.ticks = 1 - n
			fired := false
			// The replay of the pack asks too: only the walk's look fails.
			res.ix.hooks = &testHooks{alive: func() error {
				if r.ticks != 1 || fired {
					return nil
				}
				fired = true
				return errFault
			}}
			refuse(t, fmt.Sprintf("%v: step %d of %d", mode, n, steps), errFault, func() error {
				return r.run(s.refValues(), s.tips, o, &ReachReport{})
			})
			res.ix.hooks = nil
		}
	}
}

// readHook runs f before each Read.
type readHook struct {
	mapStore
	f func()
}

func (s readHook) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	s.f()
	return s.mapStore.Read(ctx, id, max)
}

func TestReachContent(t *testing.T) {
	st := mapStore{}
	inStore := st.add(Blob, []byte("in the store"))
	inPack := blobID([]byte("in the pack"))
	res := mustIndex(t, buildPack(pobj{typ: int(Blob), data: []byte("in the pack")}), nil, Limits{})
	for name, id := range map[string]ID{"store": inStore, "pack": inPack} {
		refuse(t, "a blob of the "+name+" read as a tree", ErrCorrupt, func() error {
			_, _, err := newReach(t.Context(), res, st).content(id, Tree)
			return err
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	refuse(t, "cancelled in Read", context.Canceled, func() error {
		_, _, err := newReach(ctx, res, readHook{st, cancel}).content(inStore, Blob)
		return err
	})
}

func TestReachCapture(t *testing.T) {
	tree := treeBytes(map[string]treeRef{"f": file(missingID(1))})
	res := mustIndex(t, buildPack(pobj{typ: int(Blob), data: []byte("b")}, pobj{typ: int(Tree), data: tree}), nil, Limits{})
	r := newReach(t.Context(), res, nil)
	if err := r.capture(); err != nil {
		t.Fatal(err)
	}
	if len(r.packed) != 1 || !bytes.Equal(r.packed[hashObject(Tree, tree)], tree) {
		t.Errorf("captured %d objects, want the tree alone", len(r.packed))
	}
	// The pack is replayed once.
	clear(r.packed)
	if err := r.capture(); err != nil || len(r.packed) != 0 {
		t.Errorf("the second capture brought %d objects: %v", len(r.packed), err)
	}
}

// A completed thin pack may hold an object twice (see register): the replay
// delivers it once, and capture holds and charges it once.
func TestReachCaptureOfADuplicate(t *testing.T) {
	twice := false
	for _, zFirst := range []bool{false, true} {
		st := mapStore{}
		x := treeBytes(map[string]treeRef{"f": file(missingID(1))})
		idX := st.add(Tree, x)
		var z []byte
		var idZ ID
		for i := 0; ; i++ {
			z = treeBytes(map[string]treeRef{"f": file(missingID(1)), fmt.Sprint("g", i): file(missingID(2))})
			idZ = hashObject(Tree, z)
			if (bytes.Compare(idZ[:], idX[:]) < 0) == zFirst {
				break
			}
		}
		st.add(Tree, z)
		d := append(bytes.Clone(z), treeBytes(map[string]treeRef{"h": file(missingID(3))})...)
		res := mustIndex(t, buildPack(
			pobj{typ: typeRefDelta, ref: idX, data: insertDelta(len(x), z)},
			pobj{typ: typeRefDelta, ref: idZ, data: insertDelta(len(z), d)}), st, Limits{})
		seen := map[ID]int{}
		if err := res.Walk(t.Context(), func(id ID, _ Type, _ []byte) error { seen[id]++; return nil }); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 3 || seen[idX] != 1 || seen[idZ] != 1 || seen[hashObject(Tree, d)] != 1 {
			t.Errorf("id(Z) < id(X) is %v: delivered %v, want each object once", zFirst, seen)
		}
		held := func(what string) {
			r := newReach(t.Context(), res, st)
			if err := r.capture(); err != nil {
				t.Fatal(err)
			}
			var want int64
			for _, b := range r.packed {
				want += int64(len(b)) + seenEntryBytes
			}
			if len(r.packed) != 3 || r.b.live != want {
				t.Errorf("id(Z) < id(X) is %v, %s: %d objects held, %d bytes charged, want 3 and %d", zFirst, what, len(r.packed), r.b.live, want)
			}
		}
		held("as indexed")

		// capture does not lean on the replay for that: with the mark of the
		// second copy gone, the replay delivers it, and it is still held once.
		for i := range res.ix.ents {
			if !res.ix.ents[i].dupBase {
				continue
			}
			res.ix.ents[i].dupBase = false
			clear(seen)
			if err := res.Walk(t.Context(), func(id ID, _ Type, _ []byte) error { seen[id]++; return nil }); err != nil {
				t.Fatal(err)
			}
			if seen[idZ] != 2 {
				t.Errorf("unmarked: delivered %v, want Z twice", seen)
			}
			held("delivered twice")
			twice = true
		}
	}
	if !twice {
		t.Error("no pack held an object twice: nothing was tested")
	}
}

func TestReachParse(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	h := missingID(1).String()
	for _, bad := range []string{
		"", "tree " + h, "eert " + h + "\n", "tree " + h[1:] + "\n",
		"tree " + h + "\nparent " + h[1:] + "\n",
	} {
		st := mapStore{}
		id := st.add(Commit, []byte(bad))
		refuse(t, fmt.Sprintf("commit %q", bad), ErrCorrupt, func() error {
			return newReach(t.Context(), res, st).parse(&commitNode{id: id})
		})
	}
	for _, bad := range []string{"", "object " + h, "tcejbo " + h + "\n", "object " + h[1:] + "\n"} {
		st := mapStore{}
		id := st.add(Tag, []byte(bad))
		refuse(t, fmt.Sprintf("tag %q", bad), ErrCorrupt, func() error {
			_, _, err := newReach(t.Context(), res, st).peel(id)
			return err
		})
	}
	// Every guard on a tag, on one that is right but for one thing. The right
	// one is followed to its target, which is missing.
	good := "object " + h + "\ntype blob\ntag t\n"
	follow := func(tag string) (ID, error) {
		st := mapStore{}
		id, _, err := newReach(t.Context(), res, st).peel(st.add(Tag, []byte(tag)))
		return id, err
	}
	if id, err := follow(good); id != missingID(1) || !errors.Is(err, ErrNotConnected) {
		t.Errorf("a right tag: %v %v", id, err)
	}
	for _, bad := range []string{
		"object " + h + "\ntype tag\ntag t\n", // 63 bytes
		"tcejbo " + good[len("object "):],
		"object x" + good[len("object x"):],
		"object " + h + "\nepyt blob\ntag t\n",
		"object " + h + "\ntype blob\x00123456789012345\ntag t\n",
		"object " + h + "\ntype blog\ntag t\n",
		"object " + h + "\ntype blob\ngat t\n",
		"object " + h + "\ntype blob\ntag t, no LF",
	} {
		if _, err := follow(bad); !errors.Is(err, ErrCorrupt) {
			t.Errorf("tag %q: %v", bad, err)
		}
	}
	for ident, want := range map[string]uint64{
		"a <a@e> 123 +0000":                  123,
		"a <a@e> 18446744073709551615 +0000": 1<<64 - 1,
		"a <a@e> 18446744073709551616 +0000": 0,
		"a <a@e> x":                          0,
		"123":                                0,
	} {
		if got := commitDate([]byte(ident)); got != want {
			t.Errorf("date of %q: %d, want %d", ident, got, want)
		}
	}
}

func TestReachQueue(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	q := commitQueue{{date: 1, seq: 1}, {date: 2, seq: 2}, {date: 2, seq: 3}}
	if q.Less(0, 1) || !q.Less(1, 0) || !q.Less(1, 2) || q.Less(2, 1) {
		t.Error("the queue is not newest first, then first in first out")
	}

	old := func() *commitNode { return &commitNode{date: 10, uninteresting: true, inQueue: true} }
	fresh := func() *commitNode { return &commitNode{date: 5, inQueue: true} }
	cached := fresh()
	for _, c := range []struct {
		name  string
		q     commitQueue
		cache *commitNode
		date  uint64
		want  int
		steps int
	}{
		{"empty queue", nil, nil, 20, 0, 0},
		{"the queue's head is newer", commitQueue{old()}, nil, 9, walkSlop, 0},
		{"the queue's head is as old", commitQueue{old()}, nil, 10, walkSlop, 0},
		{"nothing of interest", commitQueue{old(), old()}, nil, 20, 2, 2},
		{"one of interest", commitQueue{old(), fresh()}, nil, 20, walkSlop, 2},
		{"one of interest, remembered", commitQueue{old(), cached}, cached, 20, walkSlop, 0},
		{"the remembered one left the queue", commitQueue{old()}, &commitNode{}, 20, 2, 1},
		{"the remembered one lost its interest", commitQueue{old()}, old(), 20, 2, 1},
	} {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s: panic: %v", c.name, p)
				}
			}()
			w := &walk{reach: newReach(t.Context(), res, nil), q: c.q, cache: c.cache}
			got, err := w.stillInteresting(c.date, 3)
			if err != nil || got != c.want || w.ticks != c.steps {
				t.Errorf("%s: slop %d in %d steps, %v; want %d in %d", c.name, got, w.ticks, err, c.want, c.steps)
			}
			if c.name == "one of interest" && w.cache != c.q[1] {
				t.Error("the commit of interest is not remembered")
			}
		}()
	}
}

func TestReachVerifyCommits(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	st := mapStore{}
	empty := st.add(Tree, nil)
	parent := missingID(1)

	refuse(t, "the tree of a boundary commit cannot be read", errFault, func() error {
		r := newReach(t.Context(), res, &faultStore{mapStore: st, failRd: 1})
		return r.verifyFull([]*commitNode{{tree: empty, uninteresting: true}})
	})
	refuse(t, "a commit that is its own ancestor", ErrCorrupt, func() error {
		r := newReach(t.Context(), res, st)
		a := &commitNode{id: missingID(2), tree: empty, parents: []ID{missingID(3)}, parsed: true}
		b := &commitNode{id: missingID(3), tree: empty, parents: []ID{missingID(2)}, parsed: true}
		r.commits[a.id], r.commits[b.id] = a, b
		return r.verifyCommits([]*commitNode{a, b})
	})
	refuse(t, "no room for a parent", ErrLimit, func() error {
		r := newReach(t.Context(), res, st)
		r.b.maxLive = 0
		return r.verifyCommit(&commitNode{tree: empty, parents: []ID{parent}})
	})
	refuse(t, "a parent that is missing", ErrNotConnected, func() error {
		return newReach(t.Context(), res, st).verifyCommit(&commitNode{tree: empty, parents: []ID{parent}})
	})
}

func TestReachTrust(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	st := mapStore{}
	tree := st.add(Tree, nil)
	absent := missingID(1)

	// Trusting twice charges once, and does not forget that a tree was read.
	r := newReach(t.Context(), res, st)
	for range 2 {
		if err := errors.Join(r.trustTree(tree), r.trustBlob(absent)); err != nil {
			t.Fatal(err)
		}
		if r.b.live != 2*seenEntryBytes {
			t.Errorf("%d bytes charged, want %d", r.b.live, 2*seenEntryBytes)
		}
	}
	r.trees[tree] = treeExpanded
	if err := r.trustTree(tree); err != nil || r.trees[tree] != treeExpanded {
		t.Errorf("an expanded tree became %d: %v", r.trees[tree], err)
	}

	if err := r.verifyBlob(absent); err != nil {
		t.Errorf("a trusted blob is looked for: %v", err)
	}
	refuse(t, "a missing blob", ErrNotConnected, func() error {
		return newReach(t.Context(), res, st).verifyBlob(absent)
	})
	refuse(t, "a tree in place of a blob", ErrCorrupt, func() error {
		return newReach(t.Context(), res, st).verifyBlob(tree)
	})
}

func TestReachNextEntry(t *testing.T) {
	id := missingID(1)
	tail := " f\x00" + string(id[:])
	for _, bad := range []string{
		"9" + tail, "10064/" + tail, "777777777777" + tail, // the mode
		tail, "100644", // no mode, no space
		"100644 f", "100644 \x00" + string(id[:]), "100644 f\x00" + string(id[:19]),
	} {
		refuse(t, fmt.Sprintf("entry %q", bad), ErrCorrupt, func() error {
			_, _, _, err := nextEntry([]byte(bad))
			return err
		})
	}
	e, rest, ok, err := nextEntry([]byte("160000 m\x00" + string(id[:]) + "40000" + tail))
	if err != nil || !ok || string(e.name) != "f" || e.id != id || !e.isDir || len(rest) != 0 {
		t.Errorf("after a gitlink: %+v, %d bytes left, %v, %v", e, len(rest), ok, err)
	}
}

func TestReachCompareEntries(t *testing.T) {
	ent := func(name string, isDir bool) treeEntry { return treeEntry{name: []byte(name), isDir: isDir} }
	for _, c := range []struct {
		a, b treeEntry
		sign int
	}{
		{ent("a", false), ent("b", false), -1},
		{ent("a", false), ent("a", false), 0},
		{ent("a", true), ent("a", true), 0},
		{ent("a", false), ent("ab", false), -1},
		{ent("a", true), ent("a.b", false), 1},
		{ent("a", true), ent("a0", false), -1},
		{ent("a", true), ent("a", false), 1},
	} {
		got, back := compareEntries(c.a, c.b), compareEntries(c.b, c.a)
		if min(max(got, -1), 1) != c.sign || min(max(back, -1), 1) != -c.sign {
			t.Errorf("%s (dir %v) against %s (dir %v): %d and %d, want the sign %d",
				c.a.name, c.a.isDir, c.b.name, c.b.isDir, got, back, c.sign)
		}
	}
}

func TestReachTrees(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	st := mapStore{}
	empty := st.add(Tree, nil)
	bad := st.add(Tree, []byte("9 f\x00"+string(empty[:])))
	oneFile := treeBytes(map[string]treeRef{"f": file(missingID(2))})
	withFile := st.add(Tree, oneFile)
	absent := missingID(1)
	charge := func(int64) error { return nil }

	r := newReach(t.Context(), res, st)
	r.trees[absent] = treeTrusted
	if err := r.verifyTree(absent, nil, 0); err != nil {
		t.Errorf("a trusted tree is read: %v", err)
	}
	refuse(t, "a missing tree", ErrNotConnected, func() error {
		return newReach(t.Context(), res, st).verifyTree(absent, nil, 0)
	})
	refuse(t, "a malformed tree", ErrCorrupt, func() error {
		return newReach(t.Context(), res, st).verifyTree(bad, nil, 0)
	})

	r = newReach(t.Context(), res, st)
	r.trees[absent] = treeExpanded
	if err := r.scanBase(absent, nil, false, charge); err != nil {
		t.Errorf("an expanded base is read with no directory to pair: %v", err)
	}
	refuse(t, "a malformed base", ErrCorrupt, func() error {
		return newReach(t.Context(), res, st).scanBase(bad, nil, false, charge)
	})
	refuse(t, "no room for the entry of a base", ErrLimit, func() error {
		r := newReach(t.Context(), res, st)
		r.trees[withFile] = treeTrusted
		r.b.maxLive = int64(len(oneFile)) // the content alone
		return r.scanBase(withFile, nil, false, charge)
	})
	refuse(t, "no room for a base", ErrLimit, func() error {
		r := newReach(t.Context(), res, st)
		r.b.maxLive = 0
		return r.scanBase(empty, nil, false, charge)
	})

	if err := newReach(t.Context(), res, st).markTree(empty, maxTreeDepth); err != nil {
		t.Errorf("a tree at the depth limit: %v", err)
	}
	refuse(t, "a tree past the depth limit", ErrLimit, func() error {
		return newReach(t.Context(), res, st).markTree(empty, maxTreeDepth+1)
	})
	r = newReach(t.Context(), res, &faultStore{mapStore: st, failRd: 1})
	r.trees[empty] = treeTrusted
	if err := r.markTree(empty, 0); err != nil {
		t.Errorf("a known tree is read again: %v", err)
	}
	if err := newReach(t.Context(), res, st).markTree(absent, 0); err != nil {
		t.Errorf("a missing tree behind the refs: %v", err)
	}
}
