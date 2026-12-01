package packfile

import (
	"crypto/sha1"
	"errors"
	"io"
	"testing"
)

type failingSource struct{}

func (failingSource) Read([]byte) (int, error) { return 0, errBoom }

// A source that fails is an error out of Read and ReadByte, never a read of
// zero bytes that a caller would repeat for ever.
func TestStreamReturnsTheSourceFailure(t *testing.T) {
	s := newStream(failingSource{}, io.Discard, sha1.New(), 1<<20)
	if n, err := s.Read(make([]byte, 8)); n != 0 || !errors.Is(err, errBoom) {
		t.Errorf("Read: %d, %v", n, err)
	}
	s = newStream(failingSource{}, io.Discard, sha1.New(), 1<<20)
	if _, err := s.ReadByte(); !errors.Is(err, errBoom) {
		t.Errorf("ReadByte: %v", err)
	}
}

// A REF_DELTA that names the all-zero id is a delta with no base, whatever the
// entries around it: an entry whose id is not known yet does not answer to it.
func TestZeroIDBaseIsMissing(t *testing.T) {
	var p packBuilder
	p.blob(pattern(300, 2))
	p.add(pobj{typ: typeRefDelta, ref: ID{}, data: growDelta(10, []byte("x"))}, nil, 3)
	_, _, err := index(t, fastPack(p.objs), nil, Limits{})
	if !errors.Is(err, ErrMissingBase) {
		t.Fatalf("err = %v, want ErrMissingBase", err)
	}
}
