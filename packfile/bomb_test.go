package packfile

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Bomb tests run in a child process of this test binary under GOMEMLIMIT and,
// on Linux without the race detector, RLIMIT_AS (bomb_linux_test.go): a refusal
// that needed the memory it was meant to protect would be killed or fail to
// allocate there, instead of passing against the host's whole memory.
const bombChild = "GITPROTO_BOMB_CHILD"

func inBombChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv("GITPROTO_BOMB_INPROCESS") == "1" {
		// The coverage replay (see README) runs the bombs in this process,
		// where the cover profile sees them; no memory cap applies.
		return true
	}
	if os.Getenv(bombChild) == "1" {
		limitAddressSpace(t)
		return true
	}
	// The parent only waits for its child, which has its own heap and limits:
	// the bombs run side by side, after the serial tests (the detector's heap
	// readings among them) have finished.
	t.Parallel()
	out, err := bombChildCmd(t).CombinedOutput()
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
		t.Fatalf("child did not run the test:\n%s", out)
	}
	return false
}

// bombChildTimeout bounds one bomb child on its own clock. A bomb refuses in
// milliseconds; a child that outlives this is looping (a mutant did, and with
// its parent killed it spun for four days as an orphan, 2026-11-29 to 12-03).
const bombChildTimeout = 5 * time.Minute

// bombChildCmd re-runs t alone in a child process. The child carries its own
// -test.timeout, so it panics and exits even when nothing is left to kill it
// (parent SIGKILLed, PPID 1); the context kills it when the parent test ends.
func bombChildCmd(t *testing.T) *exec.Cmd {
	t.Helper()
	timeout := bombChildTimeout
	if d, ok := t.Deadline(); ok && time.Until(d) < timeout {
		timeout = max(time.Until(d), time.Second)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], bombChildArgs(t.Name(), timeout)...)
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(), bombChild+"=1", "GOMEMLIMIT=192MiB")
	return cmd
}

func bombChildArgs(name string, timeout time.Duration) []string {
	return []string{"-test.run=^" + name + "$", "-test.count=1", "-test.v", "-test.timeout=" + timeout.String()}
}

const bombSpin = "GITPROTO_BOMB_SPIN"

// TestBombChildSpins stands for a bomb whose bound is gone: it never returns.
// It runs only as the child of TestBombChildEndsOnItsOwn.
func TestBombChildSpins(t *testing.T) {
	if os.Getenv(bombSpin) != "1" {
		t.Skip("the child of TestBombChildEndsOnItsOwn")
	}
	for {
		time.Sleep(10 * time.Millisecond)
	}
}

// TestBombChildEndsOnItsOwn starts a looping child with the arguments every
// bomb child gets and no context, as an orphan has nobody to kill it: the
// child must end by itself, well before the watchdog.
func TestBombChildEndsOnItsOwn(t *testing.T) {
	if os.Getenv(bombChild) == "1" || os.Getenv(bombSpin) == "1" {
		t.Skip("parent only")
	}
	cmd := exec.Command(os.Args[0], bombChildArgs("TestBombChildSpins", 2*time.Second)...)
	cmd.Env = append(os.Environ(), bombSpin+"=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil || !bytes.Contains(out.Bytes(), []byte("test timed out after 2s")) {
			t.Fatalf("child ended with %v, want its own timeout:\n%s", err, out.Bytes())
		}
	case <-time.After(60 * time.Second):
		cmd.Process.Kill()
		<-done
		t.Fatal("a looping bomb child outlived 60s with nobody to kill it")
	}
}

func TestBombZlibInflatesBeyondDeclaredSize(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	// 8 MiB of zeros deflate to ~8 KiB; the entry announces 10 bytes (64 MiB
	// took 25 s to build under the race detector).
	zeros := make([]byte, 8<<20)
	pack := withTrailer(append(append(packHeader(1), entryHeader(3, 10)...), zdeflate(zeros)...))
	zeros = nil
	refuses(t, "zlib bomb", pack, nil, Limits{}, ErrCorrupt, "more than the announced")
}

func TestBombDeclaredSizeOverLimit(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	// Announces 1 GiB, ships 5 bytes: refused before any inflation.
	pack := withTrailer(append(append(packHeader(1), entryHeader(3, 1<<30)...), zdeflate([]byte("hello"))...))
	refuses(t, "declared size", pack, nil, Limits{}, ErrLimit, "the limit is")
	refuses(t, "declared size, small limit", withTrailer(append(append(packHeader(1), entryHeader(3, 101)...), zdeflate(make([]byte, 101))...)),
		nil, Limits{MaxObjectBytes: 100}, ErrLimit, "the limit is 100")
}

func TestBombObjectCount(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	refuses(t, "count 2^32-1", withTrailer(packHeader(0xffffffff)), nil, Limits{}, ErrLimit, "announces 4294967295")
	refuses(t, "count over a small limit", buildPack(pobj{typ: 3, data: []byte("a")}, pobj{typ: 3, data: []byte("b")}),
		nil, Limits{MaxObjects: 1}, ErrLimit, "announces 2")
}

func TestBombTotalBytes(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	a, b := bytes.Repeat([]byte("a"), 80), bytes.Repeat([]byte("b"), 80)
	refuses(t, "total", buildPack(pobj{typ: 3, data: a}, pobj{typ: 3, data: b}), nil,
		Limits{MaxTotalBytes: 100}, ErrLimit, "total more than 100")
}

func TestBombPackBytesInfiniteStream(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	pr, pw := io.Pipe()
	go func() {
		w := zlib.NewWriter(pw)
		pw.Write(append(packHeader(1), entryHeader(3, 100<<20)...))
		zeros := make([]byte, 64<<10)
		for {
			if _, err := w.Write(zeros); err != nil {
				return
			}
		}
	}()
	defer pr.Close()
	dir := t.TempDir()
	// The pipe feeds a zlib stream that never ends: only the pack bound stops it.
	_, err := Index(t.Context(), &limitedCounter{r: pr}, dir, nil, Limits{MaxPackBytes: 32 << 10})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v, want ErrLimit", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("%d file(s) left", len(left))
	}
}

// limitedCounter fails the test run's memory budget if the indexer reads far
// beyond the bound it was given.
type limitedCounter struct {
	r io.Reader
	n int64
}

func (l *limitedCounter) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > 64<<20 {
		return 0, errors.New("the indexer kept reading past its bound")
	}
	return n, err
}

func TestBombDeltaResultOverLimit(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	base := []byte("base")
	id := blobID(base)
	// A delta whose header announces a 1 GiB result and has no instructions.
	d := append(varint(uint64(len(base))), varint(1<<30)...)
	refuses(t, "delta result", buildPack(pobj{typ: 3, data: base}, pobj{typ: typeRefDelta, ref: id, data: d}),
		nil, Limits{}, ErrLimit, "delta result of")
	if _, err := ApplyDelta(base, d, 1<<20); !errors.Is(err, ErrLimit) {
		t.Fatalf("ApplyDelta: %v", err)
	}
}

func TestBombDeltaDepth(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	objs := []pobj{{typ: 3, data: []byte{0}}}
	for i := 1; i <= 12; i++ {
		objs = append(objs, pobj{typ: typeOfsDelta, base: i - 1, data: insertDelta(1, []byte{byte(i)})})
	}
	pack := buildPack(objs...)
	refuses(t, "depth 12 over 5", pack, nil, Limits{MaxDeltaDepth: 5}, ErrLimit, "deeper than 5")
	mustIndex(t, pack, nil, Limits{MaxDeltaDepth: 12})
	// The same chain, REF_DELTA, with the ids computed.
	refs := []pobj{{typ: 3, data: []byte{0}}}
	for i := 1; i <= 12; i++ {
		refs = append(refs, pobj{typ: typeRefDelta, ref: blobID([]byte{byte(i - 1)}), data: insertDelta(1, []byte{byte(i)})})
	}
	refuses(t, "ref depth", buildPack(refs...), nil, Limits{MaxDeltaDepth: 5}, ErrLimit, "deeper than 5")
}

func TestBombDeltaFanOutTotal(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	base := bytes.Repeat([]byte("x"), 1000)
	objs := []pobj{{typ: 3, data: base}}
	for i := 0; i < 100; i++ {
		res := append(bytes.Repeat([]byte("y"), 999), byte(i))
		objs = append(objs, pobj{typ: typeRefDelta, ref: blobID(base), data: insertDelta(len(base), res)})
	}
	pack := buildPack(objs...)
	// 101 objects of ~1000 bytes each: the total bound stops the fan-out.
	refuses(t, "fan-out", pack, nil, Limits{MaxTotalBytes: 50_000}, ErrLimit, "total more than")
	// Every inflate is counted: each delta stream twice (pass one, pass two),
	// each result once, the base twice.
	mustIndex(t, pack, nil, Limits{MaxTotalBytes: 400_000})
}

func TestBombLiveBytes(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	base := bytes.Repeat([]byte("x"), 4000)
	objs := []pobj{{typ: 3, data: base}}
	for i := 0; i < 8; i++ {
		res := append(bytes.Repeat([]byte("y"), 3999), byte(i))
		objs = append(objs, pobj{typ: typeRefDelta, ref: blobID(base), data: insertDelta(len(base), res)})
	}
	refuses(t, "live bytes", buildPack(objs...), nil, Limits{MaxLiveBytes: 3000}, ErrLimit, "held while resolving")
}

func TestBombLinks(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	var tree []byte
	for _, n := range []string{"a", "b", "c"} {
		tree = append(tree, "100644 "+n+"\x00"...)
		tree = append(tree, make([]byte, 20)...)
	}
	refuses(t, "links", buildPack(pobj{typ: 2, data: tree}), nil, Limits{MaxLinks: 2}, ErrLimit, "references between")
}

func TestBombTimeout(t *testing.T) {
	if !inBombChild(t) {
		return
	}
	// A client that trickles a valid-looking header, then entries, forever.
	r := &trickle{}
	start := time.Now()
	dir1, dir2 := t.TempDir(), t.TempDir()
	var err, err2 error
	// Bounded: a removed deadline check would loop for ever, and a loop is a
	// failure to report, not a hang.
	within(t, 30*time.Second, func() {
		_, err = Index(t.Context(), r, dir1, nil, Limits{Timeout: 150 * time.Millisecond})
	})
	if !errors.Is(err, ErrLimit) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %v, want ErrLimit well before 5s", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	within(t, 30*time.Second, func() {
		_, err2 = Index(ctx, &trickle{}, dir2, nil, Limits{})
	})
	if err2 == nil {
		t.Fatal("a cancelled context was not honoured")
	}
}

// trickle serves a pack announcing many tiny blobs, a few bytes per Read.
type trickle struct {
	buf []byte
	i   int
	seq int
}

func (r *trickle) Read(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	if r.buf == nil {
		r.buf = packHeader(1_000_000)
	}
	if r.i >= len(r.buf) {
		r.seq++
		body := []byte{byte(r.seq), byte(r.seq >> 8), byte(r.seq >> 16)}
		r.buf = append(r.buf[:0], entryHeader(3, len(body))...)
		r.buf = append(r.buf, zdeflate(body)...)
		r.i = 0
	}
	n := copy(p[:min(len(p), 2)], r.buf[r.i:])
	r.i += n
	return n, nil
}
