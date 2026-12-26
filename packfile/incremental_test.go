package packfile

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// gitOracle is a git of at least 2.98, the first with
// transfer.connectivityCheck: $GITPROTO_GIT298, else the git of PATH.
func gitOracle(t testing.TB) string {
	t.Helper()
	path := os.Getenv("GITPROTO_GIT298")
	if path == "" {
		p, err := exec.LookPath("git")
		if err != nil {
			t.Skip("no git")
		}
		path = p
	}
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		t.Fatalf("%s version: %v", path, err)
	}
	f := strings.Fields(string(out))
	v := strings.Split(f[2], ".")
	major, _ := strconv.Atoi(v[0])
	minor, _ := strconv.Atoi(v[1])
	if major < 2 || major == 2 && minor < 98 {
		t.Skipf("%s is %s: set GITPROTO_GIT298 to a git >= 2.98 for the oracle", path, f[2])
	}
	return path
}

// scenario is one push against one repository.
type scenario struct {
	store  mapStore
	refs   map[string]ID // visible refs
	hidden map[string]ID // refs under refs/hidden (receive.hideRefs)
	push   mapStore      // the objects of the pack
	tips   []Tip
	// thin, when set, is the pack to send instead of one built from push.
	thin []byte
}

func newScenario() *scenario {
	return &scenario{store: mapStore{}, refs: map[string]ID{}, hidden: map[string]ID{}, push: mapStore{}}
}

func (s *scenario) pack() []byte {
	if s.thin != nil {
		return s.thin
	}
	ids := slices.SortedFunc(maps.Keys(s.push), func(a, b ID) int { return bytes.Compare(a[:], b[:]) })
	var objs []pobj
	for _, id := range ids {
		o := s.push[id]
		objs = append(objs, pobj{typ: int(o.t), data: o.b})
	}
	return buildPack(objs...)
}

func (s *scenario) refValues() []ID {
	var out []ID
	for _, n := range slices.Sorted(maps.Keys(s.refs)) {
		out = append(out, s.refs[n])
	}
	return out
}

type verdicts struct {
	existing, full, incremental, auto error
	reportFull, reportInc             ReachReport
}

func (s *scenario) goVerdicts(t testing.TB) verdicts {
	t.Helper()
	ctx := context.Background()
	res, err := Index(ctx, bytes.NewReader(s.pack()), t.TempDir(), s.store, Limits{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	var v verdicts
	v.existing = CheckConnectivity(ctx, res, s.store, s.tips)
	v.reportFull, v.full = CheckReachable(ctx, res, s.store, s.refValues(), s.tips, ReachOptions{})
	v.reportInc, v.incremental = CheckReachable(ctx, res, s.store, s.refValues(), s.tips, ReachOptions{Mode: ReachIncremental})
	_, v.auto = CheckReachable(ctx, res, s.store, s.refValues(), s.tips,
		ReachOptions{Mode: ReachAuto, AutoCommits: 1, HasAutoCommits: true})
	for _, err := range []error{v.existing, v.full, v.incremental, v.auto} {
		if err != nil && !errors.Is(err, ErrNotConnected) && !errors.Is(err, ErrCorrupt) {
			t.Fatalf("a failure that is not a verdict: %v", err)
		}
	}
	// The invariant of the change: nothing CheckConnectivity refuses passes.
	if v.existing != nil && (v.full == nil || v.incremental == nil || v.auto == nil) {
		t.Fatalf("accepted what CheckConnectivity refuses (%v): full %v, incremental %v, auto %v",
			v.existing, v.full, v.incremental, v.auto)
	}
	if (v.full == nil) != (v.incremental == nil) || (v.full == nil) != (v.auto == nil) {
		t.Fatalf("verdicts differ: full %v, incremental %v, auto %v", v.full, v.incremental, v.auto)
	}
	return v
}

func writeLoose(t testing.TB, dir string, id ID, typ Type, data []byte) {
	t.Helper()
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	fmt.Fprintf(w, "%s %d\x00", typ, len(data))
	w.Write(data)
	w.Close()
	h := id.String()
	d := filepath.Join(dir, "objects", h[:2])
	if err := os.MkdirAll(d, 0o777); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d, h[2:]), z.Bytes())
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// gitAccepts sends the push to git receive-pack with the given
// transfer.connectivityCheck and reports whether every ref was accepted.
func (s *scenario) gitAccepts(t testing.TB, git, mode string) (bool, string) {
	t.Helper()
	dir := t.TempDir()
	gitCmd(t, dir, nil, "init", "-q", "--bare", ".")
	for id, o := range s.store {
		writeLoose(t, dir, id, o.t, o.b)
	}
	var refs strings.Builder
	for n, id := range s.refs {
		fmt.Fprintf(&refs, "%s %s\n", id, n)
	}
	for n, id := range s.hidden {
		fmt.Fprintf(&refs, "%s %s\n", id, n)
	}
	writeFile(t, filepath.Join(dir, "packed-refs"), []byte(refs.String()))
	var in bytes.Buffer
	var names []string
	for i, tip := range s.tips {
		name := fmt.Sprintf("refs/tags/new%d", i)
		if tip.Want == Commit {
			name = fmt.Sprintf("refs/heads/new%d", i)
		}
		names = append(names, name)
		line := strings.Repeat("0", 40) + " " + tip.ID.String() + " " + name
		if i == 0 {
			line += "\x00report-status"
		}
		in.WriteString(pkt(line))
	}
	in.WriteString("0000")
	in.Write(s.pack())
	cmd := exec.Command(git, "-c", "transfer.connectivityCheck="+mode, "-c", "receive.hideRefs=refs/hidden",
		"-c", "receive.autogc=false", "receive-pack", dir)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	cmd.Stdin = &in
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	log := out.String() + errb.String()
	if !strings.Contains(out.String(), "unpack ok") {
		return false, fmt.Sprintf("%v: %s", err, log)
	}
	for _, n := range names {
		if !strings.Contains(out.String(), "ok "+n+"\n") {
			return false, log
		}
	}
	return true, log
}

var gitModes = []string{"full", "incremental", "auto=1"}

// sameAsGit compares the Go verdict with receive-pack's in every mode.
func (s *scenario) sameAsGit(t testing.TB, git string, goErr error) {
	t.Helper()
	for _, mode := range gitModes {
		ok, log := s.gitAccepts(t, git, mode)
		if ok != (goErr == nil) {
			t.Fatalf("mode %s: git accepts=%v, Go: %v\n%s", mode, ok, goErr, log)
		}
	}
}

// Object builders.

func treeBytes(entries map[string]treeRef) []byte {
	names := slices.Collect(maps.Keys(entries))
	sort.Slice(names, func(i, j int) bool {
		key := func(n string) string {
			if entries[n].mode == "40000" {
				return n + "/"
			}
			return n
		}
		return key(names[i]) < key(names[j])
	})
	var b []byte
	for _, n := range names {
		e := entries[n]
		b = append(b, e.mode+" "+n+"\x00"...)
		b = append(b, e.id[:]...)
	}
	return b
}

type treeRef struct {
	mode string
	id   ID
}

func file(id ID) treeRef { return treeRef{"100644", id} }
func dir(id ID) treeRef  { return treeRef{"40000", id} }

func commitBytes(tree ID, date int, msg string, parents ...ID) []byte {
	s := "tree " + tree.String() + "\n"
	for _, p := range parents {
		s += "parent " + p.String() + "\n"
	}
	return fmt.Appendf(nil, "%sauthor a <a@e> %d +0000\ncommitter a <a@e> %d +0000\n\n%s\n", s, date, date, msg)
}

func (m mapStore) tree(e map[string]treeRef) ID { return m.add(Tree, treeBytes(e)) }
func (m mapStore) commit(tree ID, date int, parents ...ID) ID {
	return m.add(Commit, commitBytes(tree, date, "c", parents...))
}

func missingID(n byte) ID { return ID{0xde, 0xad, n} }

// adversarial returns the named pushes with whether they are connected.
func adversarial() map[string]struct {
	s    *scenario
	ok   bool
	lax  bool // CheckConnectivity accepts it although git refuses it
	note string
} {
	type c = struct {
		s    *scenario
		ok   bool
		lax  bool
		note string
	}
	out := map[string]c{}
	// base: one ref, one commit with a/b/f.
	base := func() (*scenario, ID) {
		s := newScenario()
		f := s.store.add(Blob, []byte("f"))
		b := s.store.tree(map[string]treeRef{"f": file(f)})
		a := s.store.tree(map[string]treeRef{"b": dir(b)})
		root := s.store.tree(map[string]treeRef{"a": dir(a)})
		head := s.store.commit(root, 100)
		s.refs["refs/heads/main"] = head
		return s, head
	}
	deep := func(s *scenario, m mapStore, leaf ID) ID {
		d2 := m.tree(map[string]treeRef{"leaf": file(leaf)})
		d1 := m.tree(map[string]treeRef{"b": dir(d2)})
		return m.tree(map[string]treeRef{"a": dir(d1)})
	}
	tip := func(s *scenario, id ID) { s.tips = append(s.tips, Tip{id, Commit}) }

	s, head := base()
	blob := s.push.add(Blob, []byte("new"))
	tip(s, s.push.commit(deep(s, s.push, blob), 200, head))
	out["objects only in the pack"] = c{s: s, ok: true}

	s, head = base()
	tip(s, s.push.commit(deep(s, s.push, missingID(1)), 200, head))
	out["missing blob deep in a new tree"] = c{s: s}

	s, head = base()
	root := s.push.tree(map[string]treeRef{"z": dir(missingID(2))})
	tip(s, s.push.commit(root, 200, head))
	out["missing tree"] = c{s: s}

	s, _ = base()
	root = s.push.tree(map[string]treeRef{})
	tip(s, s.push.commit(root, 200, missingID(3)))
	out["absent parent"] = c{s: s}

	s, head = base()
	secret := s.store.add(Blob, []byte("hidden"))
	hroot := s.store.tree(map[string]treeRef{"s": file(secret)})
	s.hidden["refs/hidden/x"] = s.store.commit(hroot, 150, head)
	tip(s, s.push.commit(deep(s, s.push, secret), 200, head))
	out["object reachable only from a hidden ref"] = c{s: s, ok: true}

	// A tree the store holds, no ref reaches, with a blob it does not have.
	s, head = base()
	holed := s.store.tree(map[string]treeRef{"gone": file(missingID(4))})
	tip(s, s.push.commit(s.push.tree(map[string]treeRef{"d": dir(holed)}), 200, head))
	out["dangling incomplete tree of the store"] = c{s: s, lax: true}

	s, head = base()
	bad := s.store.commit(s.store.tree(map[string]treeRef{"gone": file(missingID(5))}), 150, head)
	tip(s, s.push.commit(s.push.tree(map[string]treeRef{}), 200, bad))
	out["dangling incomplete parent"] = c{s: s, lax: true}

	s, _ = base()
	tg := s.store.add(Tag, fmt.Appendf(nil, "object %s\ntype commit\ntag t\ntagger a <a@e> 1 +0000\n\nm\n", missingID(6)))
	s.tips = []Tip{{tg, 0}}
	out["dangling tag to nothing"] = c{s: s, lax: true}

	s, head = base()
	f := s.store.add(Blob, []byte("g"))
	tip(s, s.push.commit(s.push.tree(map[string]treeRef{"d": dir(f)}), 200, head))
	out["blob where a tree is named"] = c{s: s}

	s, head = base()
	tree := s.store.tree(map[string]treeRef{})
	tip(s, s.push.commit(s.push.tree(map[string]treeRef{"d": file(tree)}), 200, head))
	out["tree where a blob is named"] = c{s: s}

	s, head = base()
	link := s.push.tree(map[string]treeRef{"sub": {"160000", missingID(7)}})
	tip(s, s.push.commit(link, 200, head))
	out["gitlink to an absent commit"] = c{s: s, ok: true}

	s, head = base()
	s.refs = map[string]ID{}
	tip(s, s.push.commit(s.push.tree(map[string]treeRef{"d": dir(holed)}), 200, head))
	s.store.tree(map[string]treeRef{"gone": file(missingID(4))})
	out["no ref at all"] = c{s: s, lax: true}

	// A thin pack: a REF_DELTA against a blob of the store.
	s, head = base()
	old := []byte("f")
	now := []byte("ff")
	delta := []byte{1, 2, 0x90, 1, 1, 'f'}
	nb := blobID(now)
	nt := treeBytes(map[string]treeRef{"f": file(nb)})
	nc := commitBytes(hashObject(Tree, nt), 200, "thin", head)
	s.thin = buildPack(pobj{typ: typeRefDelta, ref: blobID(old), data: delta},
		pobj{typ: int(Tree), data: nt}, pobj{typ: int(Commit), data: nc})
	tip(s, hashObject(Commit, nc))
	out["thin pack"] = c{s: s, ok: true}
	return out
}

func TestReachableAdversarial(t *testing.T) {
	for name, c := range adversarial() {
		t.Run(name, func(t *testing.T) {
			v := c.s.goVerdicts(t)
			if (v.full == nil) != c.ok {
				t.Fatalf("want ok=%v, got %v", c.ok, v.full)
			}
			if wantExisting := c.ok || c.lax; (v.existing == nil) != wantExisting {
				t.Fatalf("CheckConnectivity: want ok=%v, got %v", wantExisting, v.existing)
			}
		})
	}
}

func TestReachableAdversarialAsGit(t *testing.T) {
	git := gitOracle(t)
	for name, c := range adversarial() {
		t.Run(name, func(t *testing.T) {
			err := c.s.goVerdicts(t).full
			if name != "tree where a blob is named" {
				c.s.sameAsGit(t, git, err)
				return
			}
			// git's full walk does not read what a blob entry names, so it
			// accepts this push; its incremental check refuses it, as this
			// package does in every mode.
			for _, mode := range gitModes {
				ok, log := c.s.gitAccepts(t, git, mode)
				if ok != (mode == "full") {
					t.Errorf("mode %s: git accepts=%v\n%s", mode, ok, log)
				}
			}
		})
	}
}

// chooser turns bytes into choices: the random tests and the fuzzer share the
// generator. Exhausted bytes choose 0.
type chooser struct{ b []byte }

func (c *chooser) n(n int) int {
	if len(c.b) == 0 {
		return 0
	}
	v := int(c.b[0])
	c.b = c.b[1:]
	return v % n
}

// files is a snapshot: path to content.
type files map[string]string

func (f files) write(m mapStore, prefix string) ID {
	entries := map[string]treeRef{}
	subdirs := map[string]bool{}
	for p, content := range f {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		if d, _, nested := strings.Cut(rest, "/"); nested {
			subdirs[d] = true
		} else {
			entries[rest] = file(m.add(Blob, []byte(content)))
		}
	}
	for d := range subdirs {
		entries[d] = dir(f.write(m, prefix+d+"/"))
	}
	return m.tree(entries)
}

var paths = []string{"a", "b", "d/a", "d/b", "d/e/a", "d/e/b", "e/a", "e/f/a"}

func (c *chooser) mutate(f files) files {
	g := maps.Clone(f)
	for range 1 + c.n(3) {
		p := paths[c.n(len(paths))]
		if c.n(4) == 0 {
			delete(g, p)
		} else {
			g[p] = strconv.Itoa(c.n(6))
		}
	}
	return g
}

type commitInfoT struct {
	id ID
	f  files
}

// reachableFrom adds the closure of id in m to seen.
func reachableFrom(m mapStore, id ID, seen map[ID]bool) {
	o, ok := m[id]
	if !ok || seen[id] {
		return
	}
	seen[id] = true
	for _, to := range linksOf(o.t, o.b) {
		reachableFrom(m, to, seen)
	}
}

func linksOf(t Type, b []byte) []ID {
	var out []ID
	switch t {
	case Commit:
		for _, l := range bytes.Split(b, []byte("\n")) {
			if len(l) == 0 {
				break
			}
			if k, v, ok := bytes.Cut(l, []byte(" ")); ok && (string(k) == "tree" || string(k) == "parent") {
				id, _ := hexID(v)
				out = append(out, id)
			}
		}
	case Tree:
		for rest := b; ; {
			e, more, ok, err := nextEntry(rest)
			if !ok || err != nil {
				break
			}
			rest = more
			out = append(out, e.id)
		}
	}
	return out
}

// generate makes a repository with history, dangling commits and skewed dates,
// a push of new commits on top of it, and then holes: in the pack, or in what
// of the store no ref reaches.
func generate(data []byte) *scenario {
	c := &chooser{data}
	s := newScenario()
	hist := []commitInfoT{}
	mk := func(m mapStore, parents []commitInfoT) commitInfoT {
		f := files{"a": "0", "d/a": "1", "d/e/a": "2"}
		var ids []ID
		if len(parents) > 0 {
			f = parents[0].f
			for _, p := range parents {
				ids = append(ids, p.id)
			}
		}
		f = c.mutate(f)
		date := 1000 + len(hist)*10
		if c.n(4) == 0 {
			date = 900 + c.n(30)*10 // clock skew
		}
		tree := f.write(m, "")
		return commitInfoT{m.commit(tree, date, ids...), f}
	}
	pick := func(from []commitInfoT) []commitInfoT {
		if len(from) == 0 {
			return nil
		}
		p := []commitInfoT{from[len(from)-1-c.n(len(from))]}
		if c.n(5) == 0 {
			p = append(p, from[c.n(len(from))])
		}
		return p
	}
	for range 1 + c.n(12) {
		hist = append(hist, mk(s.store, pick(hist)))
	}
	for i := range 1 + c.n(3) {
		s.refs[fmt.Sprintf("refs/heads/r%d", i)] = hist[c.n(len(hist))].id
	}
	all := slices.Clone(hist)
	news := mapStore{}
	var last commitInfoT
	for range 1 + c.n(4) {
		last = mk(news, pick(all))
		all = append(all, last)
	}
	s.tips = []Tip{{last.id, Commit}}
	for id, o := range news {
		if _, held := s.store[id]; !held {
			s.push[id] = o
		}
	}
	// Holes.
	kept := map[ID]bool{}
	for _, r := range s.refs {
		reachableFrom(s.store, r, kept)
	}
	ordered := func(m mapStore, skip map[ID]bool) []ID {
		var ids []ID
		for id := range m {
			if !skip[id] && id != last.id {
				ids = append(ids, id)
			}
		}
		slices.SortFunc(ids, func(a, b ID) int { return bytes.Compare(a[:], b[:]) })
		return ids
	}
	for range c.n(3) {
		from, skip := s.push, map[ID]bool(nil)
		if c.n(2) == 0 {
			from, skip = s.store, kept
		}
		if ids := ordered(from, skip); len(ids) > 0 {
			delete(from, ids[c.n(len(ids))])
		}
	}
	return s
}

func randomData(seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, 160)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// pushIsReachable reports whether every object of the pack is reached from the
// tips: CheckConnectivity also checks the links of the others, git does not.
func (s *scenario) pushIsReachable() bool {
	all := mapStore{}
	maps.Copy(all, s.store)
	maps.Copy(all, s.push)
	seen := map[ID]bool{}
	for _, t := range s.tips {
		reachableFrom(all, t.ID, seen)
	}
	for id := range s.push {
		if !seen[id] {
			return false
		}
	}
	return true
}

// caseCount is $GITPROTO_REACH_CASES, else def: each case writes a pack to
// disk, which costs a sync.
func caseCount(def int) int {
	if n, err := strconv.Atoi(os.Getenv("GITPROTO_REACH_CASES")); err == nil && n > 0 {
		return n
	}
	return def
}

func TestReachableRandom(t *testing.T) {
	n := caseCount(400)
	var accepted, lax, inc int
	for seed := range n {
		s := generate(randomData(uint64(seed)))
		v := s.goVerdicts(t)
		if v.full == nil {
			accepted++
		} else if v.existing == nil {
			lax++
		}
		if v.reportInc.Mode == ReachIncremental {
			inc++
		}
	}
	t.Logf("%d pushes: %d accepted, %d refused only by CheckReachable, %d incremental", n, accepted, lax, inc)
	if accepted < n/10 || accepted > n*9/10 || lax == 0 || inc == 0 {
		t.Fatalf("the generator does not cover: %d/%d accepted, %d lax, %d incremental", accepted, n, lax, inc)
	}
}

func TestReachableRandomAsGit(t *testing.T) {
	git := gitOracle(t)
	n := caseCount(100)
	var compared, accepted int
	for seed := 0; compared < n; seed++ {
		s := generate(randomData(uint64(seed)))
		if !s.pushIsReachable() {
			continue
		}
		compared++
		v := s.goVerdicts(t)
		if v.full == nil {
			accepted++
		}
		t.Run(strconv.Itoa(seed), func(t *testing.T) { s.sameAsGit(t, git, v.full) })
		if t.Failed() {
			return
		}
	}
	t.Logf("%d pushes compared with git in modes %v: %d accepted", compared, gitModes, accepted)
}

func FuzzReachable(f *testing.F) {
	for seed := range 8 {
		f.Add(randomData(uint64(seed)), []byte(nil))
	}
	f.Add([]byte{}, []byte("100644 a\x00aaaaaaaaaaaaaaaaaaaa"))
	f.Add(randomData(3), []byte("40000 d\x00bbbbbbbbbbbbbbbbbbbb160000 m\x00cccccccccccccccccccc"))
	f.Fuzz(func(t *testing.T, data, rawTree []byte) {
		if len(data) > 512 || len(rawTree) > 4096 {
			return
		}
		s := generate(data)
		if len(rawTree) > 0 {
			// Arbitrary bytes as a tree the store holds, named by the push.
			raw := s.store.add(Tree, rawTree)
			root := s.push.tree(map[string]treeRef{"x": dir(raw)})
			parent := s.refValues()[0]
			s.tips = append(s.tips, Tip{s.push.commit(root, 5000, parent), Commit})
		}
		ctx := context.Background()
		res, err := Index(ctx, bytes.NewReader(s.pack()), t.TempDir(), s.store, Limits{})
		if err != nil {
			t.Fatalf("Index: %v", err)
		}
		existing := CheckConnectivity(ctx, res, s.store, s.tips)
		var got [2]error
		for i, mode := range []ReachMode{ReachFull, ReachIncremental} {
			_, got[i] = CheckReachable(ctx, res, s.store, s.refValues(), s.tips, ReachOptions{Mode: mode})
			if existing != nil && got[i] == nil {
				t.Fatalf("%v accepts what CheckConnectivity refuses: %v", mode, existing)
			}
		}
		// Arbitrary tree bytes may be refused by one mode for an entry the
		// other trusted: compare the generated pushes only.
		if len(rawTree) == 0 && (got[0] == nil) != (got[1] == nil) {
			t.Fatalf("full %v, incremental %v", got[0], got[1])
		}
	})
}

func TestReachableBounds(t *testing.T) {
	ctx := context.Background()
	s := newScenario()
	head := s.store.commit(s.store.tree(map[string]treeRef{}), 100)
	s.refs["refs/heads/main"] = head
	tree := s.store.tree(map[string]treeRef{})
	for range maxTreeDepth + 2 {
		tree = s.store.tree(map[string]treeRef{"d": dir(tree)})
	}
	s.tips = []Tip{{s.push.commit(tree, 200, head), Commit}}
	res := mustIndex(t, s.pack(), s.store, Limits{})
	for _, mode := range []ReachMode{ReachFull, ReachIncremental} {
		_, err := CheckReachable(ctx, res, s.store, s.refValues(), s.tips, ReachOptions{Mode: mode})
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("%v: a %d deep tree: %v", mode, maxTreeDepth+2, err)
		}
		for _, o := range []ReachOptions{{Mode: mode, MaxWorkBytes: 100}, {Mode: mode, MaxLiveBytes: 300}} {
			if _, err := CheckReachable(ctx, res, s.store, s.refValues(), s.tips, o); !errors.Is(err, ErrLimit) {
				t.Fatalf("%+v: %v", o, err)
			}
		}
	}
	for _, o := range []ReachOptions{{Mode: 9}, {MaxWorkBytes: -1}, {MaxLiveBytes: -1}} {
		if _, err := CheckReachable(ctx, res, s.store, s.refValues(), s.tips, o); err == nil {
			t.Fatalf("%+v accepted", o)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := CheckReachable(cancelled, res, s.store, s.refValues(), s.tips, ReachOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// The walk stops at what the refs reach: a push of one commit on a long history
// does not read the history.
func TestReachableReadsFollowThePush(t *testing.T) {
	s := newScenario()
	var head ID
	blob := s.store.add(Blob, []byte("x"))
	for i := range 500 {
		tree := s.store.tree(map[string]treeRef{"f" + strconv.Itoa(i): file(blob)})
		if i == 0 {
			head = s.store.commit(tree, 100)
		} else {
			head = s.store.commit(tree, 100+i, head)
		}
	}
	s.refs["refs/heads/main"] = head
	s.tips = []Tip{{s.push.commit(s.push.tree(map[string]treeRef{"new": file(s.push.add(Blob, []byte("n")))}), 1000, head), Commit}}
	st := &countingStore{mapStore: s.store}
	res := mustIndex(t, s.pack(), st, Limits{})
	for _, mode := range []ReachMode{ReachFull, ReachIncremental} {
		st.reads = 0
		rep, err := CheckReachable(context.Background(), res, st, s.refValues(), s.tips, ReachOptions{Mode: mode})
		if err != nil || rep.NewCommits != 1 || rep.Mode != mode {
			t.Fatalf("%+v %v", rep, err)
		}
		// The walk goes a few commits (git's SLOP) past the last new one.
		if st.reads > 12 {
			t.Fatalf("%v: %d store reads", mode, st.reads)
		}
	}
}

type countingStore struct {
	mapStore
	reads int
}

func (c *countingStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	c.reads++
	return c.mapStore.Read(ctx, id, max)
}

func TestReachAutoThreshold(t *testing.T) {
	s := newScenario()
	head := s.store.commit(s.store.tree(map[string]treeRef{}), 100)
	s.refs["refs/heads/main"] = head
	tip := head
	for i := range 3 {
		tip = s.push.commit(s.push.tree(map[string]treeRef{}), 200+i, tip)
	}
	s.tips = []Tip{{tip, Commit}}
	res := mustIndex(t, s.pack(), s.store, Limits{})
	for _, c := range []struct {
		o    ReachOptions
		want ReachMode
	}{
		{ReachOptions{Mode: ReachAuto}, ReachIncremental},
		{ReachOptions{Mode: ReachAuto, AutoCommits: 3, HasAutoCommits: true}, ReachIncremental},
		{ReachOptions{Mode: ReachAuto, AutoCommits: 2, HasAutoCommits: true}, ReachFull},
		{ReachOptions{Mode: ReachAuto, HasAutoCommits: true}, ReachFull},
		{ReachOptions{}, ReachFull},
	} {
		rep, err := CheckReachable(context.Background(), res, s.store, s.refValues(), s.tips, c.o)
		if err != nil || rep.Mode != c.want || rep.NewCommits != 3 {
			t.Fatalf("%+v: %+v %v", c.o, rep, err)
		}
	}
}

func TestParseReachMode(t *testing.T) {
	auto := func(n uint64) ReachOptions {
		return ReachOptions{Mode: ReachAuto, AutoCommits: n, HasAutoCommits: true}
	}
	for in, want := range map[string]ReachOptions{
		"full": {}, "FULL": {}, "Incremental": {Mode: ReachIncremental}, "auto": {Mode: ReachAuto},
		"auto=0": auto(0), "AUTO=7": auto(7), "auto=2k": auto(2048), "auto=1m": auto(1 << 20),
		"auto=1g": auto(1 << 30), "auto=0x10": auto(16), "auto=010": auto(8), "auto= +5": auto(5),
	} {
		if got, ok := ParseReachMode(in); !ok || got != want {
			t.Errorf("%q: %+v %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "fast", "auto=", "auto=-1", "auto=x", "auto=1_0", "auto=0b1",
		"auto=18446744073709551615k", "auto=99999999999999999999"} {
		if got, ok := ParseReachMode(in); ok || got != (ReachOptions{}) {
			t.Errorf("%q: %+v %v", in, got, ok)
		}
	}
	for m, want := range map[ReachMode]string{ReachFull: "full", ReachIncremental: "incremental", ReachAuto: "auto", 7: "ReachMode(7)"} {
		if m.String() != want {
			t.Errorf("%d: %s", m, m)
		}
	}
}
