package packwrite

import (
	"context"
	"errors"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// unbounded is a source whose Read pays no attention to the limit it is given.
type unbounded struct{ *fake }

func (u unbounded) Read(ctx context.Context, id packfile.ID, _ int) (packfile.Type, []byte, error) {
	return u.fake.Read(ctx, id, 1<<30)
}

// An object over MaxObjectBytes is not parsed, even when the source hands it
// over: the limit is the plan's, not a favour of the source.
func TestReadChecksWhatTheSourceReturns(t *testing.T) {
	f := newFake()
	data := treeBody(ent{"f", f.put(packfile.Blob, []byte("x"))})
	tree := f.put(packfile.Tree, data)
	for _, tc := range []struct {
		max int
		ok  bool
	}{{len(data), true}, {len(data) - 1, false}} {
		lim := Limits{MaxObjectBytes: tc.max}
		b := newBuilder(context.Background(), unbounded{f}, lim, &Plan{})
		_, got, err := b.read(tree)
		if tc.ok && (err != nil || len(got) != len(data)) {
			t.Errorf("max %d: %d bytes, %v", tc.max, len(got), err)
		}
		if !tc.ok && (!errors.Is(err, packfile.ErrLimit) || got != nil) {
			t.Errorf("max %d: %d bytes, %v", tc.max, len(got), err)
		}
	}
}

// What a tree of the client holds is charged to MaxPlanBytes, and the mark that
// passes it ends the plan: nothing more is read.
func TestMarkTreeStopsAtMaxPlanBytes(t *testing.T) {
	f := newFake()
	blob := f.put(packfile.Blob, []byte("x"))
	tree := f.put(packfile.Tree, treeBody(ent{"f", blob}))
	for _, tc := range []struct {
		max int64
		ok  bool
	}{{2 * seenBytes, true}, {2*seenBytes - 1, false}} {
		lim := Limits{MaxPlanBytes: tc.max, MaxObjectBytes: 1 << 20}
		b := newBuilder(context.Background(), f, lim, &Plan{})
		err := b.markTree(tree)
		_, marked := b.seen[blob]
		if tc.ok && (err != nil || !marked) {
			t.Errorf("max %d: marked %v, %v", tc.max, marked, err)
		}
		if !tc.ok && (!errors.Is(err, ErrRefused) || !errors.Is(err, packfile.ErrLimit) || marked) {
			t.Errorf("max %d: marked %v, %v", tc.max, marked, err)
		}
	}
}
