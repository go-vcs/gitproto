package exit1

import (
	"os"
	"testing"
)

func TestOK(t *testing.T) {}

// Every test passes, the binary exits 1: only go test's exit status is red.
func TestMain(m *testing.M) {
	m.Run()
	os.Exit(1)
}
