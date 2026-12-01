package packfile

// deltaHeader decodes the two size varints that start every delta
// (gitformat-pack: "the base and target sizes, both in the size encoding").
// n is the number of bytes consumed.
func deltaHeader(d []byte) (baseSize, resultSize uint64, n int, err error) {
	var vals [2]uint64
	for i := range vals {
		var v uint64
		shift := uint(0)
		for {
			if n >= len(d) {
				return 0, 0, 0, corrupt("delta header truncated")
			}
			if shift > 35 {
				return 0, 0, 0, corrupt("delta size varint too long")
			}
			c := d[n]
			n++
			v |= uint64(c&0x7f) << shift
			shift += 7
			if c&0x80 == 0 {
				break
			}
		}
		vals[i] = v
	}
	return vals[0], vals[1], n, nil
}

// ApplyDelta applies a git delta to base and returns the result. The delta's
// base size must equal len(base), its result size must not exceed maxResult
// (checked before the result is allocated), and the instructions must produce
// exactly the announced size: a copy outside the base, an insert past the
// end, the reserved instruction 0x00 and trailing bytes are refused.
func ApplyDelta(base, delta []byte, maxResult int) ([]byte, error) {
	bs, rs, i, err := deltaHeader(delta)
	if err != nil {
		return nil, err
	}
	if bs != uint64(len(base)) {
		return nil, corrupt("delta base size %d, base has %d bytes", bs, len(base))
	}
	if maxResult < 0 {
		return nil, limitErr("delta result bound %d is negative", maxResult)
	}
	if rs > uint64(maxResult) {
		return nil, limitErr("delta result of %d bytes exceeds %d", rs, maxResult)
	}
	out := make([]byte, rs)
	o := 0
	for i < len(delta) {
		op := delta[i]
		i++
		switch {
		case op&0x80 != 0:
			var off, size uint64
			for b := 0; b < 4; b++ {
				if op&(1<<b) != 0 {
					if i >= len(delta) {
						return nil, corrupt("delta copy truncated")
					}
					off |= uint64(delta[i]) << (8 * b)
					i++
				}
			}
			for b := 0; b < 3; b++ {
				if op&(0x10<<b) != 0 {
					if i >= len(delta) {
						return nil, corrupt("delta copy truncated")
					}
					size |= uint64(delta[i]) << (8 * b)
					i++
				}
			}
			if size == 0 {
				size = 0x10000
			}
			if off > uint64(len(base)) || size > uint64(len(base))-off {
				return nil, corrupt("delta copy %d+%d outside a base of %d bytes", off, size, len(base))
			}
			if size > uint64(len(out)-o) {
				return nil, corrupt("delta writes past its announced result size")
			}
			o += copy(out[o:], base[off:off+size])
		case op != 0:
			n := int(op)
			if n > len(delta)-i {
				return nil, corrupt("delta insert truncated")
			}
			if n > len(out)-o {
				return nil, corrupt("delta writes past its announced result size")
			}
			o += copy(out[o:], delta[i:i+n])
			i += n
		default:
			return nil, corrupt("delta uses the reserved instruction 0")
		}
	}
	if o != len(out) {
		return nil, corrupt("delta produced %d bytes, announced %d", o, len(out))
	}
	return out, nil
}
