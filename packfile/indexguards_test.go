package packfile

import (
	"compress/flate"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
)

// rawEntry returns a one-entry pack whose entry bytes are exactly e.
func rawEntry(e ...byte) []byte {
	return append(packHeader(1), e...)
}

func TestEntryHeaderGuards(t *testing.T) {
	cases := []struct {
		name string
		pack []byte
		is   error
		want string
	}{
		// Six header bytes reach shift 32: accepted by the varint guard, then
		// refused by the size limit. A seventh byte is refused as a bad varint.
		{"6-byte size varint", rawEntry(0xb0, 0x80, 0x80, 0x80, 0x80, 0x01), ErrLimit, ""},
		{"7-byte size varint", rawEntry(0xb0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01), ErrCorrupt, "too long"},
		{"ofs offset of 7 bytes", rawEntry(0x60, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00), ErrCorrupt, "outside the pack"},
		// After these seven bytes the offset is exactly 2^49 and one more byte
		// is announced: the bound is inclusive.
		{"ofs offset of exactly 2^49", rawEntry(0x60, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xff, 0x80, 0x00), ErrCorrupt, "overflows"},
		// One below: the offset is 2^49-128, the guard lets the next byte in.
		{"ofs offset just under 2^49", rawEntry(0x60, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0xfe, 0x80, 0x00), ErrCorrupt, "outside the pack"},
		{"ofs offset of 9 bytes", rawEntry(0x60, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00), ErrCorrupt, "overflows"},
		{"ofs zero distance", rawEntry(0x60, 0x00), ErrCorrupt, "outside the pack"},
		{"ofs header cut", rawEntry(0x60, 0x80), ErrCorrupt, "truncated"},
		{"invalid type 0", rawEntry(0x00), ErrCorrupt, "invalid entry type"},
		{"invalid type 5", rawEntry(0x50), ErrCorrupt, "invalid entry type"},
	}
	for _, c := range cases {
		_, _, err := index(t, c.pack, nil, Limits{})
		if err == nil || !errors.Is(err, c.is) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %v %q, got %v", c.name, c.is, c.want, err)
		}
	}
}

// An entry no walk reached (here an OFS_DELTA that is its own base, which the
// reader cannot produce but a future change might) is never indexed with a
// zero id: resolve refuses it.
func TestResolveRefusesAnEntryNoWalkReached(t *testing.T) {
	ix := &indexer{ctx: context.Background(), lim: DefaultLimits, ids: map[ID]int32{},
		ofsKids: map[int32][]int32{}, refKids: map[ID][]int32{}}
	ix.ents = []entry{{delta: typeOfsDelta, baseIdx: 0}}
	if err := ix.resolve(); !errors.Is(err, ErrMissingBase) {
		t.Errorf("resolve: %v", err)
	}
	ix.ents[0].done = true
	if err := ix.resolve(); err != nil {
		t.Errorf("resolve with every entry done: %v", err)
	}
}

func TestDuplicateObjectRefused(t *testing.T) {
	b := []byte("same")
	_, _, err := index(t, buildPack(pobj{typ: 3, data: b}, pobj{typ: 3, data: b}), nil, Limits{})
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "twice") {
		t.Errorf("duplicate: %v", err)
	}
}

// A store that returns something other than the object asked for is refused;
// its answer never reaches the pack.
func TestLyingStoreRefused(t *testing.T) {
	want := blobID([]byte("the base"))
	st := mapStore{}
	st[want] = struct {
		t Type
		b []byte
	}{Blob, []byte("not the base")}
	pack := buildPack(pobj{typ: typeRefDelta, data: insertDelta(8, []byte("xy")), ref: want})
	_, _, err := index(t, pack, st, Limits{})
	if err == nil || errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("lying store: %v", err)
	}
}

type noProgress struct{}

func (noProgress) Read([]byte) (int, error) { return 0, nil }

func TestNoProgressSource(t *testing.T) {
	_, err := Index(context.Background(), noProgress{}, t.TempDir(), nil, Limits{})
	if !errors.Is(err, io.ErrNoProgress) {
		t.Errorf("a source that never delivers: %v", err)
	}
}

func TestStreamLimitAndEmptyRead(t *testing.T) {
	s := newStream(strings.NewReader("abcdef"), io.Discard, sha1.New(), 4)
	if n, err := s.Read(nil); n != 0 || err != nil {
		t.Errorf("empty read: %d %v", n, err)
	}
	p := make([]byte, 10)
	if n, err := s.Read(p); n != 4 || err != nil {
		t.Errorf("read clipped at the limit: %d %v", n, err)
	}
	if _, err := s.Read(p); !errors.Is(err, ErrLimit) {
		t.Errorf("read past the limit: %v", err)
	}
	if _, err := s.ReadByte(); !errors.Is(err, ErrLimit) {
		t.Errorf("byte past the limit: %v", err)
	}
	if _, err := s.Read(p[:1]); !errors.Is(err, ErrLimit) {
		t.Errorf("one byte past the limit: %v", err)
	}
}

func TestValidateLimits(t *testing.T) {
	if err := (Limits{MaxObjectBytes: math.MaxInt32}).Validate(); err != nil {
		t.Errorf("MaxInt32 refused: %v", err)
	}
	if math.MaxInt == math.MaxInt32 {
		return
	}
	over := int64(math.MaxInt32)
	over++ // a variable: on a 32-bit int the constant would not compile
	if err := (Limits{MaxObjectBytes: int(over)}).Validate(); err == nil {
		t.Error("MaxInt32+1 accepted")
	}
}

type seqReader struct {
	data []byte
	err  error // returned after data
}

func (r *seqReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestInflateExact(t *testing.T) {
	cases := []struct {
		name string
		src  *seqReader
		is   error // nil: accepted
		want string
	}{
		{"exact then EOF", &seqReader{[]byte("abc"), io.EOF}, nil, ""},
		{"short", &seqReader{[]byte("ab"), io.EOF}, ErrCorrupt, "inflates to 2"},
		{"long", &seqReader{[]byte("abcd"), io.EOF}, ErrCorrupt, "more than"},
		{"exact then failure", &seqReader{[]byte("abc"), errBoom}, errBoom, ""},
		{"failure inside", &seqReader{[]byte("ab"), errBoom}, errBoom, ""},
	}
	for _, c := range cases {
		err := inflateExact(c.src, 3, io.Discard)
		switch {
		case c.is == nil && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.is != nil && (!errors.Is(err, c.is) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %v %q, got %v", c.name, c.is, c.want, err)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestWrapInflate(t *testing.T) {
	other := errors.New("disk on fire")
	passes := []error{limitErr("x"), context.Canceled, timeoutErr{}, other}
	for _, e := range passes {
		if got := wrapInflate(e); got != e {
			t.Errorf("%v rewrapped as %v", e, got)
		}
	}
	for _, e := range []error{io.ErrUnexpectedEOF, flate.CorruptInputError(3), zlib.ErrChecksum, zlib.ErrHeader} {
		if got := wrapInflate(e); !errors.Is(got, ErrCorrupt) {
			t.Errorf("%v became %v, want ErrCorrupt", e, got)
		}
	}
	if got := zlibHeaderErr(other); got != other {
		t.Errorf("zlibHeaderErr rewrapped %v", got)
	}
	for _, e := range []error{zlib.ErrHeader, io.EOF, io.ErrUnexpectedEOF} {
		if got := zlibHeaderErr(e); !errors.Is(got, ErrCorrupt) {
			t.Errorf("zlibHeaderErr(%v) = %v", e, got)
		}
	}
}
