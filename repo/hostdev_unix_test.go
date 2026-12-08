//go:build unix

package repo

import (
	"io/fs"
	"testing"
	"time"
)

const hostDevUnsupported = false

type noSysInfo struct{}

func (noSysInfo) Name() string       { return "x" }
func (noSysInfo) Size() int64        { return 0 }
func (noSysInfo) Mode() fs.FileMode  { return 0 }
func (noSysInfo) ModTime() time.Time { return time.Time{} }
func (noSysInfo) IsDir() bool        { return true }
func (noSysInfo) Sys() any           { return nil }

func TestDevOfInfoWithoutDevice(t *testing.T) {
	if dev, ok, err := devOfInfo(noSysInfo{}); err == nil || ok || dev != 0 {
		t.Fatalf("%v %v %v", dev, ok, err)
	}
}
