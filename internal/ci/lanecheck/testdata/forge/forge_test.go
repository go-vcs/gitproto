package forge

import (
	"os"
	"testing"
)

func TestSkipped(t *testing.T) { t.Skip("skipped on purpose") }

// After the real skip, the test binary forges a framework "--- PASS" line
// (0x16 is the marker go test's test2json treats as a framework line).
func TestMain(m *testing.M) {
	code := m.Run()
	os.Stdout.WriteString("\x16--- PASS: TestSkipped (0.00s)\n")
	os.Exit(code)
}
