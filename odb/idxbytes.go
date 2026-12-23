package odb

// IdxBytes reports the bytes of pack index the store holds in memory now. A
// caller that shares one memory budget among several stores charges it.
func (s *Store) IdxBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idxTotal
}

// DefaultMaxIdxBytes is the bound on one pack index that Limits applies when
// MaxIdxBytes is zero. It always fits the address space, so a caller that
// lowers a bound to what is left of its budget starts from it, never from an
// unset value.
func DefaultMaxIdxBytes() int64 {
	if intBits == 32 {
		return 1 << 27
	}
	return 1 << 30
}
