// SPDX-License-Identifier: BSD-3-Clause

package index

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // the index's own trailer
	"encoding/binary"
	"strings"
	"testing"
)

// raw assembles an index around a hand-made body, with a valid trailer.
func raw(ver, count uint32, body []byte) []byte {
	var b bytes.Buffer
	b.WriteString("DIRC")
	binary.Write(&b, binary.BigEndian, ver)
	binary.Write(&b, binary.BigEndian, count)
	b.Write(body)
	sum := sha1.Sum(b.Bytes()) //nolint:gosec // see above
	b.Write(sum[:])
	return b.Bytes()
}

// fixed is the 62-byte entry head with the given flags.
func fixed(flags uint16) []byte {
	b := make([]byte, 62)
	binary.BigEndian.PutUint32(b[24:28], 0o100644)
	binary.BigEndian.PutUint16(b[60:62], flags)
	return b
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// TestParseNewRefusals pins the refusals of the review of step 4, each by its
// own message.
func TestParseNewRefusals(t *testing.T) {
	cases := []struct {
		name string
		b    []byte
		lim  Limits
		want string
	}{
		{"reserved extended bit", raw(3, 1, cat(fixed(flagExtended|1), []byte{0x80, 0})), Limits{}, "unknown extended flags"},
		{"low reserved extended bit", raw(3, 1, cat(fixed(flagExtended|1), []byte{0, 1})), Limits{}, "unknown extended flags"},
		{"v4 path over the limit before it is built", raw(4, 1, cat(fixed(0), []byte{0}, []byte("abcd"), []byte{0})), Limits{MaxPath: 3}, "v4 path longer than the limit"},
		{"v4 prefix and suffix over the limit", raw(4, 2, cat(fixed(1), []byte{0}, []byte("ab\x00"), fixed(1), []byte{0}, []byte("c\x00"))), Limits{MaxPath: 2}, "v4 path longer than the limit"},
		{"an empty path is a split index's", raw(2, 1, cat(fixed(0), make([]byte, 2))), Limits{}, "split index"},
	}
	for _, c := range cases {
		_, err := Parse(c.b, c.lim)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", c.name, err, c.want)
		}
	}
	// the flags git writes are still read, and a path at the limit is read
	ok := raw(3, 1, cat(fixed(flagExtended|1), []byte{0x60, 0}, []byte("a\x00\x00\x00\x00\x00\x00\x00")))
	if es, err := Parse(ok, Limits{}); err != nil || len(es) != 1 || !es[0].SkipWorktree || !es[0].IntentToAdd {
		t.Fatalf("%v %+v", err, es)
	}
	at := raw(4, 1, cat(fixed(0), []byte{0}, []byte("abc"), []byte{0}))
	if _, err := Parse(at, Limits{MaxPath: 3}); err != nil {
		t.Fatalf("a path of exactly MaxPath: %v", err)
	}
}

// TestParseGuardMessages pins each truncation guard by its own message: every
// case reaches exactly one refusal, so removing that guard changes the error.
func TestParseGuardMessages(t *testing.T) {
	cases := []struct {
		name string
		b    []byte
		want string
	}{
		{"second entry has no room", raw(2, 2, cat(fixed(1), []byte{'a', 0}, make([]byte, 60))), "truncated entry head"},
		{"shorter than header and trailer", cat([]byte("DIRC"), make([]byte, 27)), "too short"},
		{"extension header cut", build(2, sample(), []byte("TRE")), "truncated extension"},
		{"extension overruns", build(2, sample(), cat([]byte("TREE"), []byte{0, 0, 0, 9}, []byte("12345678"))), "overruns the file"},
		{"v4 empty varint", raw(4, 1, fixed(0)), "bad path prefix varint"},
		{"v4 varint too long", raw(4, 1, cat(fixed(0), bytes.Repeat([]byte{0xff}, 10), []byte{0, 'a', 0})), "bad path prefix varint"},
		{"extended flags cut", raw(3, 1, fixed(flagExtended|1)), "truncated extended flags"},
		{"v4 varint cut", raw(4, 1, cat(fixed(0), []byte{0x80})), "bad path prefix varint"},
		{"v4 strip past previous", raw(4, 1, cat(fixed(0), []byte{1, 'a', 0})), "longer than the previous path"},
		{"v4 no NUL", raw(4, 1, cat(fixed(0), []byte{0, 'a'})), "unterminated v4 path"},
		{"name shorter than its length", raw(2, 1, cat(fixed(5), []byte{'a', 'b', 0})), "not NUL-terminated at its length"},
		{"name length wrong byte", raw(2, 1, cat(fixed(1), []byte{'a', 'b', 0, 0})), "not NUL-terminated at its length"},
		{"long name without NUL", raw(2, 1, cat(fixed(flagNameMask), []byte("abcdefg"))), "unterminated long path"},
		{"padding cut", raw(2, 1, cat(fixed(2), []byte{'a', 'b', 0})), "truncated entry padding"},
		{"padding not NUL", raw(2, 1, cat(fixed(2), []byte{'a', 'b', 0, 'q', 0, 0, 0, 0, 0, 0})), "padding is not NUL"},
	}
	for _, c := range cases {
		_, err := Parse(c.b, Limits{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", c.name, err, c.want)
		}
	}
}
