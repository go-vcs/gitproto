//go:build unix

package odb

import (
	"errors"
	"io/fs"
	"os"
	"testing"
)

// foreignInfo is a FileInfo whose Sys is not the system's stat.
type foreignInfo struct{ fs.FileInfo }

func (foreignInfo) Sys() any { return nil }

// A probe that cannot compare says no: the store then looks for the object
// elsewhere, where a yes would answer from a pack it knows nothing about.
func TestDirProbeCannotTell(t *testing.T) {
	_, d, _, fi := probeDir(t)
	if d.same("pack/a.pack", foreignInfo{fi}) {
		t.Error("same = true for a FileInfo without a stat")
	}
	if !d.same("pack/a.pack", fi) {
		t.Fatal("same = false for the open file")
	}
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	if d.same("pack/a.pack", fi) {
		t.Error("same = true from a closed probe")
	}
}

func TestDirProbeOnAClosedRoot(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if d, err := newDirProbe(root); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("newDirProbe = %v, %v, want %v", d, err, os.ErrClosed)
	}
}
