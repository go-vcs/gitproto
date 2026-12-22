package ewah

import "encoding/binary"

// Encode serializes b, of nbits bits, in the layout Decode reads. It is the
// writer that tests and tools use to make bitmaps; git's own writer makes other
// (equivalent) run lengths. b must be Words(nbits) long with no bit set past nbits.
func Encode(b Bits, nbits int) []byte {
	var words []uint64
	for i := 0; i < len(b); {
		var bit uint64
		var k uint64
		for i < len(b) && (b[i] == 0 || b[i] == ^uint64(0)) && (k == 0 || b[i]&1 == bit) {
			bit = b[i] & 1
			k++
			i++
		}
		j := i
		for j < len(b) && b[j] != 0 && b[j] != ^uint64(0) {
			j++
		}
		m := uint64(j - i)
		words = append(words, bit|k<<1|m<<33)
		words = append(words, b[i:j]...)
		i = j
	}
	// the position of the last run-length word
	var last uint64
	for i := 0; i < len(words); {
		last = uint64(i)
		i += 1 + int(words[i]>>33)
	}
	out := make([]byte, 8+8*len(words)+4)
	binary.BigEndian.PutUint32(out, uint32(nbits))
	binary.BigEndian.PutUint32(out[4:], uint32(len(words)))
	for i, w := range words {
		binary.BigEndian.PutUint64(out[8+8*i:], w)
	}
	binary.BigEndian.PutUint32(out[8+8*len(words):], uint32(last))
	return out
}
