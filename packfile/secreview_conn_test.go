package packfile

// Regression tests for the findings of the security review of the pull
// request, connectivity part.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// slowStore answers every lookup after a millisecond, whatever the context.
type slowStore struct {
	mapStore
	calls   atomic.Int64
	expired atomic.Int64
	ctx     context.Context
}

func (s *slowStore) Type(_ context.Context, id ID) (Type, bool, error) {
	s.calls.Add(1)
	if s.ctx.Err() != nil {
		s.expired.Add(1)
	}
	time.Sleep(time.Millisecond)
	return Blob, true, nil
}

// An expired context ends CheckConnectivity with an error, never with "connected",
// and no lookup is made long after the expiry (the store ignores its context).
func TestConnectivityExpiredContext(t *testing.T) {
	var tree []byte
	const n = 2000
	for i := 0; i < n; i++ {
		tree = append(tree, "100644 "...)
		tree = append(tree, name4(i)...)
		tree = append(tree, 0)
		var id ID
		binary.BigEndian.PutUint32(id[:], uint32(i+1))
		tree = append(tree, id[:]...)
	}
	res := mustIndex(t, buildPack(pobj{typ: 2, data: tree}), nil, Limits{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	st := &slowStore{ctx: ctx}
	err := CheckConnectivity(ctx, res, st, nil)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("err = %v, want the timeout (ErrLimit)", err)
	}
	if st.expired.Load() > 1 {
		t.Fatalf("%d lookups after the context expired", st.expired.Load())
	}
	// An ended context is an error even when nothing needs the store.
	done, stop := context.WithCancel(context.Background())
	stop()
	if err := CheckConnectivity(done, res, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	empty := mustIndex(t, buildPack(pobj{typ: 3, data: []byte("x")}), nil, Limits{})
	if err := CheckConnectivity(done, empty, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled, nothing to look up: %v", err)
	}
}

// Ballast shipped as a delta on a thin base is not laundered by the base: no
// tip names it.
func TestCheckReferencedThinBallast(t *testing.T) {
	st := mapStore{}
	a := []byte("store base")
	aid := st.add(Blob, a)
	ballast := bytes.Repeat([]byte("ballast "), 1000)
	res := mustIndex(t, buildPack(pobj{typ: typeRefDelta, ref: aid, data: insertDelta(len(a), ballast)}), st, Limits{})
	if err := CheckReferenced(context.Background(), res, nil); !errors.Is(err, ErrUnreferenced) {
		t.Fatalf("ballast on a thin base passed: %v", err)
	}
}
