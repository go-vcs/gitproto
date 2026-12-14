package odb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadConfigChecksWhatItOpened: the stat before the open sees a regular
// file, but what the open returns was swapped for something else in between
// (the race the stat-before-open leaves). The check on the opened handle must
// refuse it, so readConfig never reads from it.
func TestReadConfigChecksWhatItOpened(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config")
	if err := os.WriteFile(p, []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := sys.openPath
	sys.openPath = func(string) (*os.File, error) {
		// The swap: the path now names a directory.
		return os.Open(dir)
	}
	t.Cleanup(func() { sys.openPath = old })

	b, err := readConfig(p)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readConfig(swapped for a directory) = %q, %v, want the not-a-regular-file refusal", b, err)
	}
}
