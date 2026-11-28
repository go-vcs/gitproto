package packfile

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hashObject is the independent oracle of the object id: the standard
// library's SHA-1, which the package itself does not use (it uses SHA-1DC).
func hashObject(t Type, data []byte) ID {
	h := sha1.New()
	h.Write(objHeader(t, len(data)))
	h.Write(data)
	var id ID
	h.Sum(id[:0])
	return id
}

// pobj is one entry of a hand-built pack.
type pobj struct {
	typ  int    // 1..4, or typeOfsDelta / typeRefDelta
	data []byte // content, or the delta payload
	base int    // OFS_DELTA: index of the base entry
	ref  ID     // REF_DELTA: the base
}

func zdeflate(b []byte) []byte {
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	w.Write(b)
	w.Close()
	return z.Bytes()
}

func entryHeader(typ int, size int) []byte {
	n := uint64(size)
	c := byte(typ)<<4 | byte(n&15)
	n >>= 4
	var h []byte
	for n > 0 {
		h = append(h, c|0x80)
		c = byte(n & 0x7f)
		n >>= 7
	}
	return append(h, c)
}

func ofsBytes(d int64) []byte {
	b := []byte{byte(d & 0x7f)}
	for d >>= 7; d > 0; d >>= 7 {
		d--
		b = append([]byte{0x80 | byte(d&0x7f)}, b...)
	}
	return b
}

func withTrailer(body []byte) []byte {
	s := sha1.Sum(body)
	return append(append([]byte(nil), body...), s[:]...)
}

func packHeader(count uint32) []byte {
	h := []byte("PACK\x00\x00\x00\x02")
	return binary.BigEndian.AppendUint32(h, count)
}

func buildPack(objs ...pobj) []byte {
	b := packHeader(uint32(len(objs)))
	offs := make([]int64, len(objs))
	for i, o := range objs {
		offs[i] = int64(len(b))
		b = append(b, entryHeader(o.typ, len(o.data))...)
		switch o.typ {
		case typeOfsDelta:
			b = append(b, ofsBytes(offs[i]-offs[o.base])...)
		case typeRefDelta:
			b = append(b, o.ref[:]...)
		}
		b = append(b, zdeflate(o.data)...)
	}
	return withTrailer(b)
}

// insertDelta is a delta that turns a base of baseSize bytes into result.
func insertDelta(baseSize int, result []byte) []byte {
	d := varint(uint64(baseSize))
	d = append(d, varint(uint64(len(result)))...)
	for len(result) > 0 {
		n := min(len(result), 127)
		d = append(d, byte(n))
		d = append(d, result[:n]...)
		result = result[n:]
	}
	return d
}

// copyDelta copies [off, off+size) of the base size times.
func copyDelta(baseSize, off, size, times int) []byte {
	d := varint(uint64(baseSize))
	d = append(d, varint(uint64(size*times))...)
	for i := 0; i < times; i++ {
		d = append(d, copyOp(off, size)...)
	}
	return d
}

func copyOp(off, size int) []byte {
	op := byte(0x80)
	var args []byte
	for b := 0; b < 4; b++ {
		if v := byte(off >> (8 * b)); v != 0 {
			op |= 1 << b
			args = append(args, v)
		}
	}
	for b := 0; b < 3; b++ {
		if v := byte(size >> (8 * b)); v != 0 {
			op |= 0x10 << b
			args = append(args, v)
		}
	}
	return append([]byte{op}, args...)
}

func varint(v uint64) []byte {
	var b []byte
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

func blobID(data []byte) ID { return hashObject(Blob, data) }

func index(t *testing.T, pack []byte, st Store, lim Limits) (*Result, string, error) {
	t.Helper()
	dir := t.TempDir()
	res, err := Index(t.Context(), bytes.NewReader(pack), dir, st, lim)
	return res, dir, err
}

func mustIndex(t *testing.T, pack []byte, st Store, lim Limits) *Result {
	t.Helper()
	res, _, err := index(t, pack, st, lim)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func refuses(t *testing.T, name string, pack []byte, st Store, lim Limits, want error, msg string) {
	t.Helper()
	res, dir, err := index(t, pack, st, lim)
	if err == nil || !errors.Is(err, want) || !strings.Contains(err.Error(), msg) {
		t.Errorf("%s: err = %v (result %v), want %v mentioning %q", name, err, res != nil, want, msg)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("%s: refused pack left %d file(s) in the quarantine", name, len(left))
	}
}

// ---- git --------------------------------------------------------------------

func gitCmd(t testing.TB, dir string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e",
		"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, errb.String())
	}
	return out.Bytes()
}

func needGit(t testing.TB) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
}

// gitStore serves a repository's objects with git cat-file.
type gitStore struct {
	t   testing.TB
	dir string
}

func (g gitStore) Type(ctx context.Context, id ID) (Type, bool, error) {
	cmd := exec.CommandContext(ctx, "git", "cat-file", "-t", id.String())
	cmd.Dir = g.dir
	out, err := cmd.Output()
	if err != nil {
		return 0, false, nil
	}
	return typeFromName(strings.TrimSpace(string(out))), true, nil
}

func (g gitStore) Read(ctx context.Context, id ID, max int) (Type, []byte, error) {
	typ, ok, _ := g.Type(ctx, id)
	if !ok {
		return 0, nil, ErrNotFound
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", typ.String(), id.String())
	cmd.Dir = g.dir
	out, err := cmd.Output()
	if err != nil {
		return 0, nil, err
	}
	if len(out) > max {
		return 0, nil, errors.New("too big")
	}
	return typ, out, nil
}

func typeFromName(s string) Type {
	switch s {
	case "commit":
		return Commit
	case "tree":
		return Tree
	case "blob":
		return Blob
	case "tag":
		return Tag
	}
	return 0
}

// mapStore is an in-memory Store.
type mapStore map[ID]struct {
	t Type
	b []byte
}

func (m mapStore) Type(_ context.Context, id ID) (Type, bool, error) {
	o, ok := m[id]
	return o.t, ok, nil
}
func (m mapStore) Read(_ context.Context, id ID, max int) (Type, []byte, error) {
	o, ok := m[id]
	if !ok {
		return 0, nil, ErrNotFound
	}
	if len(o.b) > max {
		return 0, nil, errors.New("too big")
	}
	return o.t, o.b, nil
}

func (m mapStore) add(t Type, b []byte) ID {
	id := hashObject(t, b)
	m[id] = struct {
		t Type
		b []byte
	}{t, b}
	return id
}

func writeFile(t testing.TB, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
