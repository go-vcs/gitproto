//go:build unix

package repo

import (
	"io/fs"
	"testing"
)

type noSys struct{ fs.FileInfo }

func (noSys) Sys() any { return nil }

func TestHostOwnerWithoutStat(t *testing.T) {
	if o, err := hostPlatform().owner("/x", noSys{}); err == nil {
		t.Errorf("owner %q without file information", o)
	}
}
