package packwrite

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

func needGit(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git binary")
	}
}

func gitEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com",
	)
}

// gitIn runs git in dir with stdin and returns its stdout.
func gitIn(t testing.TB, dir string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return out.Bytes()
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(string(gitIn(t, dir, nil, args...)))
}

func write(t testing.TB, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustID(t testing.TB, hex string) packfile.ID {
	t.Helper()
	id, err := packfile.ParseID(hex)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func ids(t testing.TB, hex ...string) []packfile.ID {
	var out []packfile.ID
	for _, h := range hex {
		out = append(out, mustID(t, h))
	}
	return out
}

// text is a file of n lines, version v of it: lines differ with v so that
// versions delta well against each other.
func text(n, v int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i%17 == v%17 {
			fmt.Fprintf(&b, "line %d changed in version %d, with some more words in it\n", i, v)
		} else {
			fmt.Fprintf(&b, "line %d of the file, unchanged and long enough to be worth a delta\n", i)
		}
	}
	return b.String()
}

type fixture struct {
	dir     string // the work tree
	commits []string
	tags    []string // annotated tags, the last is a tag of a tag
}

// newFixture is a repository of six commits editing one big file and a
// subdirectory, with a gitlink, an annotated tag and a tag of a tag. Its
// objects are loose.
func newFixture(t testing.TB) *fixture {
	t.Helper()
	needGit(t)
	f := &fixture{dir: t.TempDir()}
	git(t, f.dir, "init", "-q", "-b", "main")
	// one fast-import process instead of dozens of git commands: the machine
	// is short of processes.
	var s bytes.Buffer
	inline := func(path, body string) {
		fmt.Fprintf(&s, "M 100644 inline %s\ndata %d\n%s\n", path, len(body), body)
	}
	for i := 1; i <= 6; i++ {
		msg := fmt.Sprintf("commit %d\n", i)
		fmt.Fprintf(&s, "commit refs/heads/main\nmark :%d\ncommitter A <a@example.com> %d +0000\ndata %d\n%s", i, 1700000000+i*100, len(msg), msg)
		if i > 1 {
			fmt.Fprintf(&s, "from :%d\n", i-1)
		}
		inline("big.txt", text(300, i))
		inline("sub/deep/a.txt", text(40, i))
		inline("sub/b.txt", text(40, i/2))
		inline("same.txt", "never changes\n")
		if i == 2 {
			fmt.Fprintf(&s, "M 160000 %s mod\n", strings.Repeat("ab", 20))
		}
		s.WriteString("\n")
	}
	gitIn(t, f.dir, s.Bytes(), "-c", "fastimport.unpackLimit=1000", "fast-import", "--quiet")
	f.commits = strings.Fields(git(t, f.dir, "rev-list", "--reverse", "main"))
	git(t, f.dir, "tag", "-a", "-m", "tag one", "v1", f.commits[2])
	git(t, f.dir, "tag", "-a", "-m", "tag of a tag", "nested", "v1")
	f.tags = strings.Fields(git(t, f.dir, "rev-parse", "v1", "nested"))
	return f
}

func (f *fixture) objects() string { return filepath.Join(f.dir, ".git", "objects") }

// repack makes the objects packed, as git gc does.
func (f *fixture) repack(t testing.TB, args ...string) {
	t.Helper()
	git(t, f.dir, append([]string{"-c", "gc.auto=0", "repack", "-a", "-d", "-f", "-q"}, args...)...)
	git(t, f.dir, "prune-packed")
}

func openStore(t testing.TB, objects string) *odb.Store {
	t.Helper()
	s, err := odb.Open(objects, odb.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// build plans and writes a pack.
func build(t testing.TB, src Source, req Request) ([]byte, Stats) {
	t.Helper()
	if req.Limits.MinReuseRatio == 0 {
		req.Limits.MinReuseRatio = -1
	}
	p, err := NewPlan(context.Background(), src, req)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var buf bytes.Buffer
	n, err := p.Write(context.Background(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	if int(n) != buf.Len() {
		t.Fatalf("Write says %d bytes, wrote %d", n, buf.Len())
	}
	st := p.Stats()
	if st.Bytes != n {
		t.Fatalf("Stats.Bytes %d, wrote %d", st.Bytes, n)
	}
	return buf.Bytes(), st
}

// roundTrip indexes the pack with gitproto's own indexer (a thin pack is
// completed from store) and returns the objects it holds, minus the thin bases.
func roundTrip(t testing.TB, pack []byte, store packfile.Store) (map[packfile.ID]packfile.Type, *packfile.Result) {
	t.Helper()
	res, err := packfile.Index(context.Background(), bytes.NewReader(pack), t.TempDir(), store, packfile.Limits{})
	if err != nil {
		t.Fatalf("packfile.Index: %v", err)
	}
	got := map[packfile.ID]packfile.Type{}
	for id, ty := range res.Types {
		got[id] = ty
	}
	for _, b := range res.Bases {
		delete(got, b)
	}
	return got, res
}

// revObjects is what git rev-list --objects lists for the request.
func revObjects(t testing.TB, dir string, want, have []string) map[packfile.ID]bool {
	t.Helper()
	// --objects-edge runs mark_edges_uninteresting, as pack-objects does; the
	// edge lines, which start with "-", are the client's commits.
	args := []string{"rev-list", "--objects", "--objects-edge"}
	args = append(args, want...)
	for _, h := range have {
		args = append(args, "^"+h)
	}
	out := map[packfile.ID]bool{}
	for _, line := range strings.Split(git(t, dir, args...), "\n") {
		if line == "" || line[0] == '-' {
			continue
		}
		out[mustID(t, strings.Fields(line)[0])] = true
	}
	return out
}

// sameObjects compares the objects of a pack with git's.
func sameObjects(t testing.TB, got map[packfile.ID]packfile.Type, want map[packfile.ID]bool) {
	t.Helper()
	for id := range want {
		if _, ok := got[id]; !ok {
			t.Errorf("object %s is missing from the pack", id)
		}
	}
	for id := range got {
		if !want[id] {
			t.Errorf("object %s is in the pack and not in rev-list", id)
		}
	}
}

// gitAccepts feeds the pack to `git index-pack --strict` (with --fix-thin) in a
// bare repository that has the haves, then checks the repository with fsck.
func gitAccepts(t testing.TB, src string, pack []byte, want, have []string) {
	t.Helper()
	client := t.TempDir()
	git(t, client, "init", "-q", "--bare")
	for i, h := range have {
		git(t, src, "push", "-q", client, h+":refs/heads/have"+fmt.Sprint(i))
	}
	gitIn(t, client, pack, "index-pack", "--stdin", "--strict", "--fix-thin")
	for i, w := range want {
		git(t, client, "update-ref", "refs/tags/want"+fmt.Sprint(i), w)
	}
	git(t, client, "fsck", "--strict", "--no-dangling")
}

// gitPackSize is the size of the pack git itself writes for the request.
func gitPackSize(t testing.TB, dir string, want, have []string, thin bool) int {
	t.Helper()
	var in strings.Builder
	for _, w := range want {
		in.WriteString(w + "\n")
	}
	for _, h := range have {
		in.WriteString("^" + h + "\n")
	}
	args := []string{"pack-objects", "--revs", "--stdout", "--threads=1", "--delta-base-offset", "-q"}
	if thin {
		args = append(args, "--thin")
	}
	return len(gitIn(t, dir, []byte(in.String()), args...))
}

// kinds lists the entry types of a pack, in order, by walking it.
func kinds(t testing.TB, pack []byte) []int {
	t.Helper()
	if len(pack) < 32 || string(pack[:4]) != "PACK" {
		t.Fatalf("not a pack: %d bytes", len(pack))
	}
	n := int(binary.BigEndian.Uint32(pack[8:]))
	r := bytes.NewReader(pack[:len(pack)-20])
	r.Seek(12, io.SeekStart)
	var out []int
	for i := 0; i < n; i++ {
		c, _ := r.ReadByte()
		kind := int(c>>4) & 7
		for c&0x80 != 0 {
			c, _ = r.ReadByte()
		}
		switch kind {
		case 6:
			for {
				c, _ := r.ReadByte()
				if c&0x80 == 0 {
					break
				}
			}
		case 7:
			r.Seek(20, io.SeekCurrent)
		}
		zr, err := zlib.NewReader(r)
		if err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		if _, err := io.Copy(io.Discard, zr); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		out = append(out, kind)
	}
	if r.Len() != 0 {
		t.Fatalf("%d bytes after the last entry", r.Len())
	}
	return out
}

func count(ks []int, k int) int {
	n := 0
	for _, x := range ks {
		if x == k {
			n++
		}
	}
	return n
}

// ---- hand-built packs ----

func zbytes(b []byte) []byte {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func oid(t packfile.Type, data []byte) packfile.ID {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", t, len(data))
	h.Write(data)
	var id packfile.ID
	h.Sum(id[:0])
	return id
}

func varint(n uint64) []byte {
	var out []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}

// insertDelta is a delta from a base of baseLen bytes to target, by inserts only.
func insertDelta(baseLen int, target []byte) []byte {
	d := append(varint(uint64(baseLen)), varint(uint64(len(target)))...)
	for len(target) > 0 {
		n := min(len(target), 127)
		d = append(d, byte(n))
		d = append(d, target[:n]...)
		target = target[n:]
	}
	return d
}

// pb builds a pack by hand.
type pb struct {
	buf  bytes.Buffer
	offs []int64
	ids  []packfile.ID
}

func newPB() *pb {
	p := &pb{}
	p.buf.WriteString("PACK\x00\x00\x00\x02\x00\x00\x00\x00")
	return p
}

func (p *pb) add(id packfile.ID, parts ...[]byte) int64 {
	off := int64(p.buf.Len())
	for _, x := range parts {
		p.buf.Write(x)
	}
	p.offs = append(p.offs, off)
	p.ids = append(p.ids, id)
	return off
}

func (p *pb) base(kind packfile.Type, content []byte) int64 {
	return p.add(oid(kind, content), appendHeader(nil, int(kind), uint64(len(content))), zbytes(content))
}

// ofs adds an OFS_DELTA over the entry at baseOff whose result is want.
func (p *pb) ofs(kind packfile.Type, baseOff int64, baseLen int, want []byte) int64 {
	d := insertDelta(baseLen, want)
	off := int64(p.buf.Len())
	return p.add(oid(kind, want), appendHeader(nil, 6, uint64(len(d))), appendOfs(nil, uint64(off-baseOff)), zbytes(d))
}

func (p *pb) ref(kind packfile.Type, base packfile.ID, baseLen int, want []byte) int64 {
	d := insertDelta(baseLen, want)
	return p.add(oid(kind, want), appendHeader(nil, 7, uint64(len(d))), base[:], zbytes(d))
}

func (p *pb) last() packfile.ID { return p.ids[len(p.ids)-1] }

func (p *pb) bytes() []byte {
	b := append([]byte(nil), p.buf.Bytes()...)
	binary.BigEndian.PutUint32(b[8:], uint32(len(p.offs)))
	sum := sha1.Sum(b)
	return append(b, sum[:]...)
}

func (p *pb) crcs(pk []byte) []uint32 {
	ends := append(append([]int64(nil), p.offs...), int64(len(pk)-20))
	slices.Sort(ends)
	out := make([]uint32, len(p.offs))
	for i, o := range p.offs {
		k, _ := slices.BinarySearch(ends, o)
		out[i] = crc32.ChecksumIEEE(pk[o:ends[k+1]])
	}
	return out
}

func buildIdx(ids []packfile.ID, offs []int64, crcs []uint32, packSum []byte) []byte {
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return bytes.Compare(ids[order[a]][:], ids[order[b]][:]) < 0 })
	var fan [256]uint32
	for _, i := range order {
		fan[ids[i][0]]++
	}
	for i := 1; i < 256; i++ {
		fan[i] += fan[i-1]
	}
	var out bytes.Buffer
	out.Write([]byte{0xff, 't', 'O', 'c', 0, 0, 0, 2})
	for _, f := range fan {
		binary.Write(&out, binary.BigEndian, f)
	}
	for _, i := range order {
		out.Write(ids[i][:])
	}
	for _, i := range order {
		binary.Write(&out, binary.BigEndian, crcs[i])
	}
	for _, i := range order {
		binary.Write(&out, binary.BigEndian, uint32(offs[i]))
	}
	out.Write(packSum)
	sum := sha1.Sum(out.Bytes())
	out.Write(sum[:])
	return out.Bytes()
}

var packSeq int

// install writes the pack and its idx into an objects dir. tweak, if not nil,
// may change the pack bytes and the CRCs before the idx is built.
func (p *pb) install(t testing.TB, objects string, tweak tweakFn) {
	t.Helper()
	pk := p.bytes()
	crcs := p.crcs(pk)
	if tweak != nil {
		tweak(p, pk, crcs)
	}
	packSeq++
	dir := filepath.Join(objects, "pack")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, fmt.Sprintf("pack-%040d", packSeq))
	if err := os.WriteFile(name+".pack", pk, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name+".idx", buildIdx(p.ids, p.offs, crcs, pk[len(pk)-20:]), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitBody(tree packfile.ID, when int, parents ...packfile.ID) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "tree %s\n", tree)
	for _, p := range parents {
		fmt.Fprintf(&b, "parent %s\n", p)
	}
	fmt.Fprintf(&b, "author A <a@example.com> %d +0000\ncommitter A <a@example.com> %d +0000\n\nmsg %d\n", when, when, when)
	return []byte(b.String())
}

type ent struct {
	name string
	id   packfile.ID
}

// treeBody is a tree of blobs (mode 100644) in the order given, which must be
// git's.
func treeBody(es ...ent) []byte {
	var b bytes.Buffer
	for _, e := range es {
		fmt.Fprintf(&b, "100644 %s\x00", e.name)
		b.Write(e.id[:])
	}
	return b.Bytes()
}

// bareRepo is an empty bare repository whose objects directory is returned.
func bareRepo(t testing.TB) (dir, objects string) {
	t.Helper()
	needGit(t)
	dir = t.TempDir()
	git(t, dir, "init", "-q", "--bare")
	return dir, filepath.Join(dir, "objects")
}

// chain is two commits whose blob f changes, the second version stored as a
// delta of the first.
type chain struct {
	repo, objects  string
	c0, c1, b0, b1 packfile.ID
	t0, t1         packfile.ID
}

type tweakFn func(p *pb, pk []byte, crcs []uint32)

func newChain(t testing.TB, ofs bool, tweak tweakFn) *chain {
	t.Helper()
	c := &chain{}
	c.repo, c.objects = bareRepo(t)
	v0, v1 := []byte(text(100, 0)), []byte(text(100, 1))
	p := newPB()
	off := p.base(packfile.Blob, v0)
	c.b0 = p.last()
	if ofs {
		p.ofs(packfile.Blob, off, len(v0), v1)
	} else {
		p.ref(packfile.Blob, c.b0, len(v0), v1)
	}
	c.b1 = p.last()
	tb0, tb1 := treeBody(ent{"f", c.b0}), treeBody(ent{"f", c.b1})
	c.t0, c.t1 = oid(packfile.Tree, tb0), oid(packfile.Tree, tb1)
	p.base(packfile.Tree, tb0)
	p.base(packfile.Tree, tb1)
	cb0 := commitBody(c.t0, 1700000000)
	c.c0 = oid(packfile.Commit, cb0)
	p.base(packfile.Commit, cb0)
	cb1 := commitBody(c.t1, 1700000100, c.c0)
	c.c1 = oid(packfile.Commit, cb1)
	p.base(packfile.Commit, cb1)
	p.install(t, c.objects, tweak)
	return c
}

// ---- a fake source ----

type fobj struct {
	typ   packfile.Type
	data  []byte
	entry *odb.Entry // how it is "stored": nil is loose
}

type fake struct {
	objs  map[packfile.ID]*fobj
	reads int
	// twins has the objects that are stored twice: Base gives this copy, Locate
	// the one of objs.
	twins map[packfile.ID]*odb.Entry
}

// twin registers a second copy of id, stored whole, the one that deltas are over.
func (f *fake) twin(id packfile.ID, off int64) {
	if f.twins == nil {
		f.twins = map[packfile.ID]*odb.Entry{}
	}
	f.twins[id] = &odb.Entry{ID: id, Kind: int(packfile.Blob), Size: 20, ResultSize: 20, Pack: "pack-twin", Offset: off,
		HeaderLen: 2, DataLen: 30}
}

func (f *fake) Base(ctx context.Context, e *odb.Entry) (*odb.Entry, error) {
	if t := f.twins[e.BaseID]; t != nil {
		c := *t
		return &c, nil
	}
	return f.Locate(ctx, e.BaseID)
}

func newFake() *fake { return &fake{objs: map[packfile.ID]*fobj{}} }

func (f *fake) put(typ packfile.Type, data []byte) packfile.ID {
	id := oid(typ, data)
	f.objs[id] = &fobj{typ: typ, data: data}
	return id
}

// delta registers id as a stored delta over base, a blob.
func (f *fake) delta(id, base packfile.ID, off int64) {
	f.objs[id] = &fobj{typ: packfile.Blob, data: []byte(id.String()), entry: &odb.Entry{
		ID: id, Kind: odb.KindRefDelta, Size: 10, ResultSize: 20, Pack: "pack-fake", Offset: off,
		HeaderLen: 22, DataLen: 12, BaseID: base,
	}}
}

func (f *fake) Locate(ctx context.Context, id packfile.ID) (*odb.Entry, error) {
	o := f.objs[id]
	if o == nil {
		return nil, fmt.Errorf("%s: %w", id, packfile.ErrNotFound)
	}
	if o.entry != nil {
		e := *o.entry
		return &e, nil
	}
	return &odb.Entry{ID: id, Loose: true, Kind: int(o.typ), Size: uint64(len(o.data)), ResultSize: uint64(len(o.data))}, nil
}

func (f *fake) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	f.reads++
	o := f.objs[id]
	if o == nil {
		return 0, nil, fmt.Errorf("%s: %w", id, packfile.ErrNotFound)
	}
	if len(o.data) > max {
		return 0, nil, fmt.Errorf("%s: %w", id, packfile.ErrLimit)
	}
	return o.typ, o.data, nil
}

// ReadWithin charges nothing: the store's own count is tested with a store.
func (f *fake) ReadWithin(ctx context.Context, id packfile.ID, max int, _ *int64) (packfile.Type, []byte, error) {
	return f.Read(ctx, id, max)
}

func (f *fake) Type(ctx context.Context, id packfile.ID) (packfile.Type, bool, error) {
	o := f.objs[id]
	if o == nil {
		return 0, false, nil
	}
	return o.typ, true, nil
}

// commitOf is a commit whose tree holds the given blobs.
func (f *fake) commitOf(blobs []packfile.ID) packfile.ID {
	es := make([]ent, len(blobs))
	for i, b := range blobs {
		es[i] = ent{fmt.Sprintf("f%08d", i), b}
	}
	tree := f.put(packfile.Tree, treeBody(es...))
	return f.put(packfile.Commit, commitBody(tree, 1700000000))
}
