package repo

import (
	"strings"
	"testing"
)

func FuzzGitfile(f *testing.F) {
	for _, s := range []string{"gitdir: /a/b\n", "gitdir: ../x\r\n", "gitdir: ", "gitdir: a\nb", "gitdir: a\x00b", "", "gitdir:a", "gitdir: \t \n"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := parseGitfile(b)
		if err != nil {
			return
		}
		if s == "" || strings.ContainsAny(s, "\x00\r\n") || isSpace(s[len(s)-1]) {
			t.Fatalf("parseGitfile(%q) = %q", b, s)
		}
	})
}

func FuzzCommondir(f *testing.F) {
	for _, s := range []string{"../..\n", "/abs/path", "a\r\n", "", "\n", "a\nb", "a\x00", "  x  "} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := parseCommondir(b)
		if err != nil {
			return
		}
		if s == "" || strings.ContainsAny(s, "\x00\r\n") || isSpace(s[len(s)-1]) {
			t.Fatalf("parseCommondir(%q) = %q", b, s)
		}
		_ = validHEAD(b)
	})
}
