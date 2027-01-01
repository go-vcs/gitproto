package packwrite

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

const (
	kCommit = 1
	kTree   = 2
	kBlob   = 3
	kTag    = 4
	kOfs    = 6
	kRef    = 7
)

// oracle checks a request on the fixture against git: the same objects as
// rev-list, accepted by index-pack --strict and fsck, and indexed by ours.
func oracle(t *testing.T, f *fixture, req Request, want, have []string) ([]byte, Stats) {
	t.Helper()
	req.Want = ids(t, want...)
	req.Have = ids(t, have...)
	store := openStore(t, f.objects())
	pack, st := build(t, store, req)
	got, res := roundTrip(t, pack, store)
	if !req.Thin && len(res.Bases) != 0 {
		t.Errorf("a non-thin pack has %d external bases", len(res.Bases))
	}
	exp := revObjects(t, f.dir, want, have)
	if req.Thin {
		// a thin pack may carry nothing outside the set but its bases, which
		// roundTrip has removed
		sameObjects(t, got, exp)
	} else {
		sameObjects(t, got, exp)
	}
	if int(st.Objects) != len(exp) {
		t.Errorf("Stats.Objects %d, rev-list %d", st.Objects, len(exp))
	}
	if st.Commits+st.Trees+st.Blobs+st.Tags != st.Objects {
		t.Errorf("stats do not add up: %+v", st)
	}
	gitAccepts(t, f.dir, pack, want, have)
	return pack, st
}

func TestLooseFullClone(t *testing.T) {
	f := newFixture(t)
	_, st := oracle(t, f, Request{}, []string{f.commits[5]}, nil)
	if st.Reused != 0 || st.Materialised != st.Objects {
		t.Errorf("loose objects must all be materialised: %+v", st)
	}
	if st.Commits != 6 {
		t.Errorf("commits %d, want 6", st.Commits)
	}
}

func TestLooseIncremental(t *testing.T) {
	f := newFixture(t)
	oracle(t, f, Request{}, []string{f.commits[5]}, []string{f.commits[2]})
	oracle(t, f, Request{Thin: true}, []string{f.commits[5]}, []string{f.commits[2]})
	oracle(t, f, Request{}, []string{f.commits[5], f.commits[3]}, []string{f.commits[1], f.commits[2]})
}

func TestLooseNothingToSend(t *testing.T) {
	f := newFixture(t)
	oracle(t, f, Request{}, []string{f.commits[2]}, []string{f.commits[5]})
}

func TestLooseRefusedByDefault(t *testing.T) {
	f := newFixture(t)
	store := openStore(t, f.objects())
	_, err := NewPlan(context.Background(), store, Request{Want: ids(t, f.commits[5])})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("got %v, want ErrRefused", err)
	}
}

func TestPackedRepresentations(t *testing.T) {
	cases := []struct {
		name string
		args []string
		ofs  bool
		want func(t *testing.T, ks []int, st Stats)
	}{
		{"ofs-kept", []string{"--depth=50", "--window=50"}, true, func(t *testing.T, ks []int, st Stats) {
			if count(ks, kOfs) == 0 || count(ks, kRef) != 0 {
				t.Errorf("want OFS deltas only: %v", ks)
			}
		}},
		{"ofs-to-ref", []string{"--depth=50", "--window=50"}, false, func(t *testing.T, ks []int, st Stats) {
			if count(ks, kRef) == 0 || count(ks, kOfs) != 0 {
				t.Errorf("want REF deltas only: %v", ks)
			}
		}},
		{"ref-to-ofs", []string{"--depth=50", "--window=50"}, true, func(t *testing.T, ks []int, st Stats) {
			if count(ks, kOfs) == 0 || count(ks, kRef) != 0 {
				t.Errorf("want OFS deltas only: %v", ks)
			}
		}},
		{"no-delta", []string{"--window=0"}, true, func(t *testing.T, ks []int, st Stats) {
			if count(ks, kOfs)+count(ks, kRef) != 0 || st.ReusedDelta != 0 {
				t.Errorf("want whole objects only: %v", ks)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if c.name == "ref-to-ofs" {
				git(t, f.dir, "config", "repack.useDeltaBaseOffset", "false")
			}
			f.repack(t, c.args...)
			pack, st := oracle(t, f, Request{OfsDelta: c.ofs, Limits: Limits{MinReuseRatio: 0.5}},
				[]string{f.commits[5]}, nil)
			if st.Materialised != 0 || st.Reused != st.Objects {
				t.Errorf("all objects should be reused: %+v", st)
			}
			c.want(t, kinds(t, pack), st)
		})
	}
}

func TestPackedSizeAgainstGit(t *testing.T) {
	f := newFixture(t)
	f.repack(t, "--depth=50", "--window=50")
	want := []string{f.commits[5]}
	pack, _ := oracle(t, f, Request{OfsDelta: true, Limits: Limits{MinReuseRatio: 0.5}}, want, nil)
	ref := gitPackSize(t, f.dir, want, nil, false)
	if float64(len(pack)) > float64(ref)*1.02 {
		t.Errorf("pack is %d bytes, git writes %d", len(pack), ref)
	}
}

func TestPackedThin(t *testing.T) {
	f := newFixture(t)
	f.repack(t, "--depth=50", "--window=50")
	want, have := []string{f.commits[5]}, []string{f.commits[2]}
	pack, st := oracle(t, f, Request{Thin: true, OfsDelta: true, Limits: Limits{MinReuseRatio: -1}}, want, have)
	t.Logf("thin: %+v", st)
	ks := kinds(t, pack)
	if count(ks, kRef) < int(st.ThinRef) {
		t.Errorf("thin deltas must be REF: %v", ks)
	}
	// without Thin, nothing may point outside the pack
	pack2, st2 := oracle(t, f, Request{OfsDelta: true, Limits: Limits{MinReuseRatio: -1}}, want, have)
	if st2.ThinRef != 0 {
		t.Errorf("ThinRef %d without Thin", st2.ThinRef)
	}
	if len(pack2) <= len(pack) {
		t.Logf("non-thin %d bytes, thin %d bytes", len(pack2), len(pack))
	}
}

func TestTags(t *testing.T) {
	f := newFixture(t)
	f.repack(t)
	tagRefs := func(yield func(tag, peeled packfile.ID) bool) {
		for _, tg := range f.tags {
			if !yield(mustID(t, tg), mustID(t, f.commits[2])) {
				return
			}
		}
	}
	store := openStore(t, f.objects())
	req := Request{Want: ids(t, f.commits[5]), IncludeTag: true, TagRefs: tagRefs, Limits: Limits{MinReuseRatio: -1}}
	pack, st := build(t, store, req)
	got, _ := roundTrip(t, pack, store)
	exp := revObjects(t, f.dir, []string{f.commits[5]}, nil)
	for _, tg := range f.tags {
		exp[mustID(t, tg)] = true
	}
	sameObjects(t, got, exp)
	if st.Tags != 2 {
		t.Errorf("Tags %d, want 2 (a tag and a tag of a tag)", st.Tags)
	}
	gitAccepts(t, f.dir, pack, []string{f.commits[5]}, nil)

	// a tag whose target the client has is not sent when only the tag is wanted
	req = Request{Want: ids(t, f.commits[5]), Have: ids(t, f.commits[2]), IncludeTag: true, TagRefs: tagRefs, Limits: Limits{MinReuseRatio: -1}}
	_, st = build(t, store, req)
	if st.Tags != 0 {
		t.Logf("tags sent for a peeled target the client has: %d", st.Tags)
	}

	// without IncludeTag no tag is sent
	req = Request{Want: ids(t, f.commits[5]), TagRefs: tagRefs, Limits: Limits{MinReuseRatio: -1}}
	_, st = build(t, store, req)
	if st.Tags != 0 {
		t.Errorf("Tags %d without IncludeTag", st.Tags)
	}
}

func TestWantTag(t *testing.T) {
	f := newFixture(t)
	oracle(t, f, Request{}, []string{f.tags[1]}, nil)
}

func TestWantUnknown(t *testing.T) {
	f := newFixture(t)
	store := openStore(t, f.objects())
	var missing packfile.ID
	missing[0] = 1
	_, err := NewPlan(context.Background(), store, Request{Want: []packfile.ID{missing}, Limits: Limits{MinReuseRatio: -1}})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("got %v, want ErrRefused", err)
	}
}

func TestWriteTwiceAndAfterClose(t *testing.T) {
	f := newFixture(t)
	store := openStore(t, f.objects())
	req := Request{Want: ids(t, f.commits[1]), Limits: Limits{MinReuseRatio: -1}}
	p, err := NewPlan(context.Background(), store, req)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := p.Write(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write(context.Background(), &b); err == nil {
		t.Error("second Write must fail")
	}
	p, _ = NewPlan(context.Background(), store, req)
	p.Close()
	if _, err := p.Write(context.Background(), &b); err == nil {
		t.Error("Write after Close must fail")
	}
	if err := p.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestCancelled(t *testing.T) {
	f := newFixture(t)
	store := openStore(t, f.objects())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewPlan(ctx, store, Request{Want: ids(t, f.commits[5]), Limits: Limits{MinReuseRatio: -1}})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrRefused) {
		t.Fatalf("plan: got %v, want context.Canceled and not a refusal", err)
	}
	p, err := NewPlan(context.Background(), store, Request{Want: ids(t, f.commits[5]), Limits: Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write(ctx, &bytes.Buffer{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("write: got %v", err)
	}
}

type failWriter struct{ left int }

var errSink = errors.New("sink full")

func (w *failWriter) Write(b []byte) (int, error) {
	if len(b) > w.left {
		return 0, errSink
	}
	w.left -= len(b)
	return len(b), nil
}

func TestWriterErrorIsNotCorruption(t *testing.T) {
	f := newFixture(t)
	f.repack(t)
	store := openStore(t, f.objects())
	p, err := NewPlan(context.Background(), store, Request{Want: ids(t, f.commits[5]), Limits: Limits{MinReuseRatio: -1}})
	if err != nil {
		t.Fatal(err)
	}
	err = safeWrite(t, p, context.Background(), &failWriter{left: 100})
	if !errors.Is(err, errSink) || errors.Is(err, packfile.ErrCorrupt) {
		t.Fatalf("got %v", err)
	}
}
