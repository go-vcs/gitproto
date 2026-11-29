package packfile

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNTFSComponentWalkTerminates(t *testing.T) {
	within(t, 5*time.Second, func() {
		for _, c := range []struct {
			name string
			want bool
		}{
			{"abc", false},
			{"a\\b", false},
			{"a\\.git", true},
			{"a/b\\.git", false},
			{"a\\b\\git~1", true},
		} {
			if got := isNTFSDotGit(c.name); got != c.want {
				t.Errorf("isNTFSDotGit(%q) = %v", c.name, got)
			}
		}
	})
}

func TestGrowToRefusalsAndFits(t *testing.T) {
	within(t, 5*time.Second, func() {
		// room already: no charge, same slice
		b := &budget{maxLive: 1 << 20}
		s := make([]int64, 3, 8)
		if t2, err := growTo(b, s, 8); err != nil || cap(t2) != 8 || b.live != 0 {
			t.Errorf("room: err %v cap %d live %d", err, cap(t2), b.live)
		}
		// doubling fits
		if t2, err := growTo(b, s, 9); err != nil || cap(t2) < 16 || len(t2) != 3 {
			t.Errorf("doubling: err %v cap %d", err, cap(t2))
		}
		// doubling (16*8) does not fit, the exact size (9*8) does
		b = &budget{maxLive: 9 * 8}
		if t2, err := growTo(b, s, 9); err != nil || cap(t2) != 9 {
			t.Errorf("exact: err %v cap %d", err, cap(t2))
		}
		// neither fits: an error, the slice unchanged
		b = &budget{maxLive: 8 * 8}
		t2, err := growTo(b, s, 9)
		if !errors.Is(err, ErrLimit) || cap(t2) != 8 {
			t.Errorf("refused: err %v cap %d", err, cap(t2))
		}
	})
}

// A stream whose source fails reports the failure and does not spin on it.
func TestStreamSourceFailureTerminates(t *testing.T) {
	within(t, 5*time.Second, func() {
		boom := errors.New("boom")
		s := newStream(errReader{boom}, nil, nil, 1<<20)
		if n, err := s.Read(make([]byte, 10)); n != 0 || !errors.Is(err, boom) {
			t.Errorf("n %d err %v", n, err)
		}
		s = newStream(strings.NewReader(""), nil, nil, 1<<20)
		if n, err := s.Read(make([]byte, 10)); n != 0 || err == nil {
			t.Errorf("empty source: n %d err %v", n, err)
		}
	})
}
