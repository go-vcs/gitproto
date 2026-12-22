package gitproto

import (
	"path/filepath"
	"testing"
)

// A config file that does not exist says nothing about core.commitGraph: not
// off, not set, no error. A crash here is a failure, not a pass.
func TestScanConfigGraphMissingFile(t *testing.T) {
	defer func() {
		if recover() != nil {
			t.Errorf("scanConfigGraph crashed instead of answering")
		}
	}()
	off, set, err := scanConfigGraph(filepath.Join(t.TempDir(), "config"))
	if off || set || err != nil {
		t.Errorf("a missing config = off %v, set %v, err %v; want false, false, nil", off, set, err)
	}
}
