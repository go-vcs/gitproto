//go:build unix

package gitproto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/internal/alternates"
)

// FuzzParseAlternates feeds hostile objects/info/alternates content to the
// parser and to the chain walk. The walk never panics and ends; every entry
// the parser keeps is an absolute, cleaned path with no NUL (a C string in
// git); an unquote that succeeds consumes a prefix ending in a quote.
// Corpus: testdata/fuzz/FuzzParseAlternates.
func FuzzParseAlternates(f *testing.F) {
	for _, s := range []string{
		"",
		"\n",
		"# comment\n",
		"../other\n",
		"/abs/dir\n/another\n",
		"\"/srv/x\\000tail\"\n",
		"\"a\\tb\\\\c\\\"d\"\n",
		"\"\\101\"\n",
		"\"abc\"def\n",
		"\"abc",
		"a\x00b\n",
		"x\n\"\\x41\"\n#y\n",
	} {
		f.Add(s)
	}
	root, err := filepath.EvalSymlinks(f.TempDir())
	if err != nil {
		f.Fatal(err)
	}
	for _, d := range []string{"base/info", "other", "abs/dir", "x"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			f.Fatal(err)
		}
	}
	base := filepath.Join(root, "base")
	f.Fuzz(func(t *testing.T, s string) {
		for _, p := range alternates.Parse(s, base) {
			if !filepath.IsAbs(p) || strings.IndexByte(p, 0) >= 0 || p != filepath.Clean(p) {
				t.Fatalf("parseAlternates(%q) kept %q", s, p)
			}
		}
		if u, end, ok := alternates.UnquoteC(s); ok {
			if end < 2 || end > len(s) || s[end-1] != '"' {
				t.Fatalf("unquoteC(%q) = %q, %d", s, u, end)
			}
		}
		if len(s) > maxAlternatesBytes {
			return
		}
		if err := os.WriteFile(filepath.Join(base, "info", "alternates"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = checkAlternatesAt(base, 0, map[string]bool{})
	})
}
