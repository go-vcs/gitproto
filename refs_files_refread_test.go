package gitproto

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
	"github.com/go-vcs/gitproto/repo"
)

// refRead's policy for each kind of error of a Repository read.
func TestRefReadMapsEachKindOfError(t *testing.T) {
	if err := refRead(nil, "x"); err != nil {
		t.Errorf("nil: %v", err)
	}
	if err := refRead(fs.ErrNotExist, "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	var eb *errRefBound
	if err := refRead(packfile.ErrLimit, "x"); !errors.As(err, &eb) {
		t.Errorf("over the bound: %v", err)
	}
	if err := refRead(repo.ErrNotRepository, "x"); err == nil || errors.Is(err, errUnsupported) {
		t.Errorf("not regular: %v, want a hard error", err)
	}
	if err := refRead(errors.New("other"), "x"); !errors.Is(err, errUnsupported) {
		t.Errorf("other: %v", err)
	}
}
