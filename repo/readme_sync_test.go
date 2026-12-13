package repo_test

import (
	"os"
	"strings"
	"testing"
)

// funcBlock returns the text from "func serveFrom" up to and including the
// first line that is exactly "}".
func funcBlock(t *testing.T, name, src string) string {
	t.Helper()
	i := strings.Index(src, "func serveFrom(")
	if i < 0 {
		t.Fatalf("%s: no serveFrom", name)
	}
	// A Windows checkout may convert line endings (core.autocrlf).
	rest := strings.ReplaceAll(src[i:], "\r\n", "\n")
	j := strings.Index(rest, "\n}\n")
	if j < 0 {
		t.Fatalf("%s: serveFrom is not closed", name)
	}
	return rest[:j+3]
}

// The README quotes serveFrom "verbatim"; a change to the compiled function
// that is not copied to the README fails here.
func TestReadmeServeFromMatchesExample(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile("example_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := funcBlock(t, "README.md", string(readme)), funcBlock(t, "example_test.go", string(code)); got != want {
		t.Fatalf("README.md serveFrom differs from repo/example_test.go:\nREADME:\n%s\nexample_test.go:\n%s", got, want)
	}
}
