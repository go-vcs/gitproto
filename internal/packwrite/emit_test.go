package packwrite

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/packfile"
)

// ---- writing materialised objects, through a source that can be told what to do ----

type hook struct {
	*fake
	read func(h *hook, ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error)
}

func (h *hook) Read(ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
	if h.read != nil {
		return h.read(h, ctx, id, max)
	}
	return h.fake.Read(ctx, id, max)
}

func (h *hook) ReadWithin(ctx context.Context, id packfile.ID, max int, _ *int64) (packfile.Type, []byte, error) {
	return h.Read(ctx, id, max)
}

// looseHook is a commit over three incompressible loose blobs of 100 KiB.
func looseHook(t *testing.T) (*hook, *Plan) {
	t.Helper()
	f := newFake()
	r := rand.New(rand.NewSource(7))
	var blobs []packfile.ID
	for i := 0; i < 3; i++ {
		b := make([]byte, 100<<10)
		r.Read(b)
		blobs = append(blobs, f.put(packfile.Blob, b))
	}
	c := f.commitOf(blobs)
	h := &hook{fake: f}
	p, err := NewPlan(context.Background(), h, Request{Want: []packfile.ID{c}, Limits: noLimit()})
	if err != nil {
		t.Fatal(err)
	}
	return h, p
}

// safeWrite is Plan.Write, a panic made a failure of the test.
func safeWrite(t *testing.T, p *Plan, ctx context.Context, w io.Writer) error {
	t.Helper()
	type res struct {
		err error
		pan any
	}
	done := make(chan res, 1)
	go func() {
		var r res
		defer func() {
			r.pan = recover()
			done <- r
		}()
		_, r.err = p.Write(ctx, w)
	}()
	select {
	case r := <-done:
		if r.pan != nil {
			t.Fatalf("Write panicked: %v", r.pan)
		}
		return r.err
	case <-time.After(30 * time.Second):
		t.Fatal("Write does not return")
		return nil
	}
}

func TestWriteStopsWhenCancelled(t *testing.T) {
	h, p := looseHook(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.read = func(h *hook, ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
		cancel() // the first object is read, then the client goes away
		return h.fake.Read(ctx, id, max)
	}
	before := h.reads
	err := safeWrite(t, p, ctx, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if n := h.reads - before; n != 1 {
		t.Errorf("%d objects were read after the cancel, want the one that was in flight", n)
	}
}

func TestWriteStopsWhenTheSinkFails(t *testing.T) {
	h, p := looseHook(t)
	before := h.reads
	err := safeWrite(t, p, context.Background(), &failWriter{left: 100})
	if !errors.Is(err, errSink) || errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("got %v", err)
	}
	// commit, tree and the first blob: the 64 KiB buffer fills in the first blob
	if n := h.reads - before; n > 3 {
		t.Errorf("%d objects were read, the writer went on after the failure", n)
	}
}

func TestWriteReadFailureAndChangedObject(t *testing.T) {
	boom := errors.New("disk")
	cases := []struct {
		name string
		read func(h *hook, ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error)
		want error
	}{
		{"read error", func(h *hook, ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
			return 0, nil, boom
		}, boom},
		{"other type", func(h *hook, ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
			t, d, err := h.fake.Read(ctx, id, max)
			if t == packfile.Blob {
				t = packfile.Tree
			}
			return t, d, err
		}, packfile.ErrCorrupt},
		{"other size", func(h *hook, ctx context.Context, id packfile.ID, max int) (packfile.Type, []byte, error) {
			t, d, err := h.fake.Read(ctx, id, max)
			if t == packfile.Blob {
				d = d[1:]
			}
			return t, d, err
		}, packfile.ErrCorrupt},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, p := looseHook(t)
			h.read = c.read
			err := safeWrite(t, p, context.Background(), io.Discard)
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

// ---- copying stored entries: failures at every point ----

// bigPack is a commit over a tree over one 200 KiB incompressible blob, stored
// last, followed by junk inside its span.
func bigPack(t *testing.T, junk int) (objects string, commit packfile.ID) {
	t.Helper()
	_, objects = bareRepo(t)
	body := make([]byte, 200<<10)
	rand.New(rand.NewSource(1)).Read(body)
	tb := treeBody(ent{"f", oid(packfile.Blob, body)})
	cb := commitBody(oid(packfile.Tree, tb), 1700000000)
	commit = oid(packfile.Commit, cb)
	p := newPB()
	p.base(packfile.Tree, tb)
	p.base(packfile.Commit, cb)
	p.base(packfile.Blob, body)
	p.buf.Write(make([]byte, junk))
	p.install(t, objects, nil)
	return objects, commit
}

type nthCtx struct {
	context.Context
	left int
}

// Err is nil for the first left calls, context.Canceled after.
func (c *nthCtx) Err() error {
	c.left--
	if c.left < 0 {
		return context.Canceled
	}
	return nil
}

type nthWriter struct{ left int }

func (w *nthWriter) Write(b []byte) (int, error) {
	w.left--
	if w.left < 0 {
		return 0, errSink
	}
	return len(b), nil
}

// A cancellation at any check is the cancellation, never damage.
func TestCancelAtEveryPoint(t *testing.T) {
	objects, c := bigPack(t, 100<<10)
	store := openStore(t, objects)
	for _, skip := range []bool{false, true} {
		lim := noLimit()
		lim.SkipStreamCheck = skip
		failed := 0
		for k := 0; ; k++ {
			if k > 500 {
				t.Fatal("never completes")
			}
			p, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{c}, Limits: lim})
			if err != nil {
				t.Fatal(err)
			}
			err = safeWrite(t, p, &nthCtx{Context: context.Background(), left: k}, io.Discard)
			if err == nil {
				break
			}
			failed++
			if !errors.Is(err, context.Canceled) || errors.Is(err, packfile.ErrCorrupt) {
				t.Fatalf("skip=%v k=%d: got %v", skip, k, err)
			}
		}
		if failed < 10 {
			t.Errorf("skip=%v: only %d cancellation points", skip, failed)
		}
	}
}

// A failure of the sink at any write is the sink's, never damage.
func TestSinkFailsAtEveryWrite(t *testing.T) {
	objects, c := bigPack(t, 100<<10)
	store := openStore(t, objects)
	for _, skip := range []bool{false, true} {
		lim := noLimit()
		lim.SkipStreamCheck = skip
		failed := 0
		for k := 0; ; k++ {
			if k > 100 {
				t.Fatal("never completes")
			}
			p, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{c}, Limits: lim})
			if err != nil {
				t.Fatal(err)
			}
			err = safeWrite(t, p, context.Background(), &nthWriter{left: k})
			if err == nil {
				break
			}
			failed++
			if !errors.Is(err, errSink) || errors.Is(err, packfile.ErrCorrupt) {
				t.Fatalf("skip=%v k=%d: got %v", skip, k, err)
			}
		}
		if failed < 3 {
			t.Errorf("skip=%v: only %d write failures", skip, failed)
		}
	}
}

// The pack file is cut after the plan was made.
func TestPackTruncatedAfterPlan(t *testing.T) {
	cases := []struct {
		name string
		size func(n int64) int64
		msg  string
	}{
		{"to its header", func(int64) int64 { return 12 }, ""},
		{"inside the entry's header", func(n int64) int64 { return n - (200 << 10) - 40 }, ""},
		{"inside the junk after a complete stream", func(n int64) int64 { return n - 25 }, "stored bytes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			objects, cid := bigPack(t, 12)
			store := openStore(t, objects)
			p, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{cid}, Limits: noLimit()})
			if err != nil {
				t.Fatal(err)
			}
			files, _ := filepath.Glob(filepath.Join(objects, "pack", "*.pack"))
			if len(files) != 1 {
				t.Fatalf("%v", files)
			}
			st, err := os.Stat(files[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(files[0], c.size(st.Size())); err != nil {
				t.Skipf("cannot truncate an open file: %v", err)
			}
			var out bytes.Buffer
			err = safeWrite(t, p, context.Background(), &out)
			if !errors.Is(err, packfile.ErrCorrupt) {
				t.Fatalf("got %v, want ErrCorrupt", err)
			}
			if c.msg != "" && !strings.Contains(err.Error(), c.msg) {
				t.Errorf("got %q, want it to say %q", err, c.msg)
			}
		})
	}
}
