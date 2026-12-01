package packfile

// Round 6 of the security review (head 083a7dd). Each test asserts the CORRECT
// behaviour, so a test that fails here is a finding that reproduces.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
)

// R6-1: MaxQuarantineBytes is documented as bounding "what the call writes to
// its directory" (types.go:123), but the idx (idx.go:77) is written without a
// charge. A pack of tiny distinct objects costs 14 bytes per object and its
// idx 28: the directory ends at about three times the bound.
func TestR6IdxIsChargedToTheQuarantine(t *testing.T) {
	const n = 20000
	objs := make([]pobj, n)
	for i := range objs {
		objs[i] = pobj{typ: 3, data: []byte{byte(i), byte(i >> 8)}}
	}
	pack := fastPack(objs)
	lim := Limits{MaxQuarantineBytes: int64(len(pack))}
	dir := t.TempDir()
	res, err := Index(context.Background(), bytes.NewReader(pack), dir, nil, lim)
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return // refused: the idx did not fit, which is a correct answer
		}
		t.Fatal(err)
	}
	var total int64
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		fi, err := de.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += fi.Size()
	}
	if total > lim.MaxQuarantineBytes {
		t.Errorf("%d objects: the directory holds %d bytes (pack %d), MaxQuarantineBytes is %d: %.2f times the bound",
			res.Objects, total, len(pack), lim.MaxQuarantineBytes, float64(total)/float64(lim.MaxQuarantineBytes))
	}
}

type r6FailFile struct {
	packFile
	err error
}

func (f r6FailFile) Write(p []byte) (int, error) { return 0, f.err }

type r6CountReader struct {
	r *bytes.Reader
	n int64
}

func (c *r6CountReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// R6-2: a write to the quarantine that fails for a reason other than the
// bound (a full disk) does not stop the read (stream.go:76 returns early only
// for ErrLimit): the rest of the pack is read and inflated before the error
// is reported.
func TestR6StreamStopsReadingAfterAWriteError(t *testing.T) {
	old := openTemp
	defer func() { openTemp = old }()
	full := errors.New("no space left on device")
	openTemp = func(dir, pattern string) (packFile, error) {
		f, err := old(dir, pattern)
		if err != nil {
			return nil, err
		}
		return r6FailFile{f, full}, nil
	}
	big := make([]byte, 16<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	pack := fastPack([]pobj{{typ: 3, data: big}})
	src := &r6CountReader{r: bytes.NewReader(pack)}
	lim := Limits{MaxTotalBytes: 1 << 30, MaxLiveBytes: 1 << 30, MaxQuarantineBytes: 1 << 30}
	res, err := Index(context.Background(), src, t.TempDir(), nil, lim)
	if res != nil || !errors.Is(err, full) {
		t.Fatalf("a quarantine whose first write fails: result %v, err %v", res != nil, err)
	}
	if src.n > 1<<20 {
		t.Errorf("%d of %d bytes were read from the client after the first write to the quarantine had failed", src.n, len(pack))
	}
}
