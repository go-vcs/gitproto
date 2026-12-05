package gitproto_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/go-vcs/gitproto"
)

// slowOnce sleeps in its first Write, then records the bytes; a write after the
// caller returned would be seen as bytes arriving late.
type slowOnce struct {
	slept bool
	buf   bytes.Buffer
}

func (s *slowOnce) Write(p []byte) (int, error) {
	if !s.slept {
		s.slept = true
		time.Sleep(3 * time.Second) // longer than the 2 s WaitDelay of the short calls
	}
	return s.buf.Write(p)
}

// A writer slow once must still get the whole pack, with no error, and every
// byte must be in it before WritePack returns.
func TestWritePackSlowWriterGetsTheWholePack(t *testing.T) {
	f := newFixture(t)
	w := &slowOnce{}
	err := f.repo().WritePack(context.Background(), gitproto.PackRequest{Wants: []string{f.Main}}, w)
	if err != nil {
		t.Fatal(err)
	}
	n := w.buf.Len()
	if n < 12 || !bytes.HasPrefix(w.buf.Bytes(), []byte("PACK")) {
		t.Fatalf("short or odd pack: %d bytes", n)
	}
	time.Sleep(500 * time.Millisecond)
	if w.buf.Len() != n {
		t.Errorf("bytes reached the writer after WritePack returned: %d then %d", n, w.buf.Len())
	}
}
