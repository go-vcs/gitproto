// Package ewah reads the EWAH-compressed bitmaps of a git pack bitmap index
// (git's Documentation/technical/bitmap-format, "Appendix A: Serialization
// format", and ewah/ewah_io.c, v2.56.1), and holds the dense bitmaps they are
// decoded into.
//
// A serialized bitmap is: the bit count (4 bytes), the number of 64-bit words
// (4 bytes), that many big-endian words, and the position of the last
// run-length word (4 bytes). The words come in chunks: a run-length word, then
// the literal words it announces. The run-length word holds, from bit 0 up, the
// bit the run repeats (1 bit), the number of 64-bit words of that bit the run
// stands for (32 bits) and the number of literal words that follow it (31 bits).
// Bit n of the bitmap is bit n%64 of word n/64 (low bits come first).
//
// The input is untrusted. The bit count is bounded by the caller, the words by
// the bytes there are, the decoded words by the bit count, and nothing is
// allocated from a field of the stream: the caller gives the room.
package ewah

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
)

// ErrCorrupt is wrapped by every refusal of a malformed bitmap.
var ErrCorrupt = errors.New("ewah: corrupt bitmap")

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, a...))
}

// Words is the number of 64-bit words a bitmap of n bits needs.
func Words(n int) int { return (n + 63) / 64 }

// Scan checks the bitmap at the start of data without decoding it and returns
// its length in bytes. The bit count must not exceed maxBits.
func Scan(data []byte, maxBits int) (used int, err error) {
	return decode(data, maxBits, nil)
}

// Decode decodes the bitmap at the start of data into dst, which must be
// Words(maxBits) words long and all zero, and returns the bytes it used.
func Decode(data []byte, maxBits int, dst []uint64) (used int, err error) {
	if len(dst) != Words(maxBits) {
		return 0, corrupt("destination is %d words, %d bits need %d", len(dst), maxBits, Words(maxBits))
	}
	return decode(data, maxBits, dst)
}

func decode(data []byte, maxBits int, dst []uint64) (int, error) {
	if len(data) < 8 {
		return 0, corrupt("truncated header")
	}
	nbits := binary.BigEndian.Uint32(data)
	nwords := binary.BigEndian.Uint32(data[4:])
	if uint64(nbits) > uint64(maxBits) {
		return 0, corrupt("%d bits, at most %d", nbits, maxBits)
	}
	capWords := uint64(Words(int(nbits)))
	// The stream holds run-length words besides the words of the bitmap, so
	// nwords is bounded by the bytes there are, below; the words the runs stand
	// for are bounded by the bit count.
	body := uint64(nwords) * 8
	if uint64(len(data)-8) < body+4 {
		return 0, corrupt("truncated: %d words and a position need %d bytes, %d left", nwords, body+4, len(data)-8)
	}
	words := data[8 : 8+body]
	rlwPos := binary.BigEndian.Uint32(data[8+body:])
	used := int(8 + body + 4)

	var at uint64 // the next word of dst
	var last uint64
	for i := uint64(0); i < uint64(nwords); {
		last = i
		w := binary.BigEndian.Uint64(words[8*i:])
		k := (w >> 1) & 0xFFFFFFFF
		m := w >> 33
		if k+m > capWords-at {
			return 0, corrupt("runs cover more than %d words", capWords)
		}
		if i+1+m > uint64(nwords) {
			return 0, corrupt("run-length word at %d announces %d literals, %d words left", i, m, uint64(nwords)-i-1)
		}
		if dst != nil {
			if w&1 != 0 {
				for j := uint64(0); j < k; j++ {
					dst[at+j] = ^uint64(0)
				}
			}
		}
		at += k
		if dst != nil {
			for j := uint64(0); j < m; j++ {
				dst[at+j] = binary.BigEndian.Uint64(words[8*(i+1+j):])
			}
		}
		at += m
		i += 1 + m
	}
	if nwords == 0 {
		last = 0
	}
	if uint64(rlwPos) != last {
		return 0, corrupt("last run-length word is at %d, the stream says %d", last, rlwPos)
	}
	// no bit at or past the bit count
	if r := nbits % 64; r != 0 && at == capWords {
		if tail := lastWord(dst, words, at, uint64(nwords)); tail>>r != 0 {
			return 0, corrupt("a bit is set past the bit count %d", nbits)
		}
	}
	return used, nil
}

// lastWord is the word at index at-1 of the decoded bitmap. With dst it is read
// from there; for a scan it is found again from the stream (a scan has no dst).
func lastWord(dst []uint64, words []byte, at, nwords uint64) uint64 {
	if dst != nil {
		return dst[at-1]
	}
	// walk the chunks again, keeping the word that falls on at-1
	var pos uint64
	for i := uint64(0); i < nwords; {
		w := binary.BigEndian.Uint64(words[8*i:])
		k := (w >> 1) & 0xFFFFFFFF
		m := w >> 33
		if at-1 < pos+k {
			if w&1 != 0 {
				return ^uint64(0)
			}
			return 0
		}
		pos += k
		if at-1 < pos+m {
			return binary.BigEndian.Uint64(words[8*(i+1+(at-1-pos)):])
		}
		pos += m
		i += 1 + m
	}
	return 0
}

// Bits is a dense bitmap.
type Bits []uint64

// NewBits makes an all-zero bitmap for n bits.
func NewBits(n int) Bits { return make(Bits, Words(n)) }

// Has reports whether bit i is set; a bit out of range is not.
func (b Bits) Has(i int) bool {
	return i >= 0 && i>>6 < len(b) && b[i>>6]&(1<<(uint(i)&63)) != 0
}

// Set sets bit i, which must be in range.
func (b Bits) Set(i int) { b[i>>6] |= 1 << (uint(i) & 63) }

// Or sets in b the bits of o. The two have the same length.
func (b Bits) Or(o Bits) {
	for i := range b {
		b[i] |= o[i]
	}
}

// AndNot clears in b the bits of o. The two have the same length.
func (b Bits) AndNot(o Bits) {
	for i := range b {
		b[i] &^= o[i]
	}
}

// Xor flips in b the bits of o. The two have the same length.
func (b Bits) Xor(o Bits) {
	for i := range b {
		b[i] ^= o[i]
	}
}

// Count is the number of bits set.
func (b Bits) Count() int {
	n := 0
	for _, w := range b {
		n += bits.OnesCount64(w)
	}
	return n
}

// Each calls f with the index of every bit set, in increasing order, until f
// returns false.
func (b Bits) Each(f func(i int) bool) {
	for wi, w := range b {
		for w != 0 {
			j := bits.TrailingZeros64(w)
			if !f(wi<<6 + j) {
				return
			}
			w &= w - 1
		}
	}
}
