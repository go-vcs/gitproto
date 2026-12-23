package odb

// IdxBytes reports the bytes of pack index the store holds in memory now. A
// caller that shares one memory budget among several stores charges it.
func (s *Store) IdxBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idxTotal
}
