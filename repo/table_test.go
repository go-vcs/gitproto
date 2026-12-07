package repo

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

var errBoom = errors.New("boom")

func TestParseConfigKinds(t *testing.T) {
	lim := Limits{MaxConfigBytes: 64}
	if _, err := parseConfig([]byte("[core\n"), "c", lim); !errors.Is(err, ErrUnsupported) || errors.Is(err, packfile.ErrLimit) {
		t.Errorf("syntax: %v", err)
	}
	big := []byte("[core]\n\tbare = false\n\t" + strings.Repeat("a", 100) + " = 1\n")
	if _, err := parseConfig(big, "c", lim); !errors.Is(err, packfile.ErrLimit) || errors.Is(err, ErrUnsupported) {
		t.Errorf("limit: %v", err)
	}
}

func TestCheckFormatTable(t *testing.T) {
	v1 := "[core]\n\trepositoryformatversion = 1\n[extensions]\n"
	cases := []struct {
		name, cfg string
		ok        bool
	}{
		{"version not an integer", "[core]\n\trepositoryformatversion = abc\n", false},
		{"version absent", "[core]\n\tbare = true\n", true},
		{"v1 worktreeconfig maybe", v1 + "\tworktreeconfig = maybe\n", false},
		{"v1 relativeworktrees maybe", v1 + "\trelativeworktrees = maybe\n", false},
		{"v1 submodulepathconfig maybe", v1 + "\tsubmodulepathconfig = maybe\n", false},
		{"v1 worktreeconfig true", v1 + "\tworktreeconfig = true\n", true},
		{"v1 relativeworktrees true", v1 + "\trelativeworktrees = true\n", true},
		{"v1 submodulepathconfig true", v1 + "\tsubmodulepathconfig = true\n", true},
		{"v1 refstorage reftable", v1 + "\trefstorage = reftable\n", false},
		{"v1 refstorage valueless", v1 + "\trefstorage\n", false},
		{"v1 refstorage files", v1 + "\trefstorage = files\n", true},
		{"v1 refstorage Files", v1 + "\trefstorage = Files\n", false},
		{"v0 refstorage reftable", "[extensions]\n\trefstorage = reftable\n", false},
		{"v0 refstorage files", "[extensions]\n\trefstorage = files\n", false},
		{"v0 objectformat sha1", "[extensions]\n\tobjectformat = sha1\n", false},
		{"v0 compatobjectformat", "[extensions]\n\tcompatobjectformat = sha256\n", false},
		{"v0 relativeworktrees", "[extensions]\n\trelativeworktrees = true\n", false},
		{"v0 submodulepathconfig", "[extensions]\n\tsubmodulepathconfig = true\n", false},
		{"v0 noop-v1", "[extensions]\n\tnoop-v1 = x\n", false},
		{"v0 noop", "[extensions]\n\tnoop = x\n", true},
		{"v0 preciousobjects", "[extensions]\n\tpreciousobjects = true\n", true},
		{"v0 partialclone", "[extensions]\n\tpartialclone = origin\n", true},
		{"v0 worktreeconfig", "[extensions]\n\tworktreeconfig = true\n", true},
		{"v1 objectformat sha1", v1 + "\tobjectformat = sha1\n", true},
		{"v1 unknown extension", v1 + "\tzzz = 1\n", false},
		{"v0 unknown extension", "[extensions]\n\tzzz = 1\n", true},
		{"objectformat sha256", "[extensions]\n\tobjectformat = sha256\n", false},
		{"objectformat valueless", "[extensions]\n\tobjectformat\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := parseConfig([]byte(c.cfg), "c", Limits{MaxConfigBytes: 1 << 20})
			if err != nil {
				t.Fatal(err)
			}
			_, err = checkFormat(cfg, "c")
			if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrUnsupported)) {
				t.Errorf("got %v, ok want %v", err, c.ok)
			}
		})
	}
}

func TestValidHEADNul(t *testing.T) {
	for _, s := range []string{"ref: refs/heads/a\x00", "ref: refs/heads/a\x00b", "\x00" + strings.Repeat("a", 39), strings.Repeat("a", 39) + "\x00"} {
		if validHEAD([]byte(s)) {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestOwnerLookupFailure(t *testing.T) {
	err := ownershipCheck(platform{
		owner: func(*os.File, fs.FileInfo) (string, error) { return "", errBoom },
		self:  func() ([]string, error) { return []string{"1"}, nil },
	}, &Options{}, "/x", nil, nil)
	var ue *UnsafeError
	if !errors.As(err, &ue) || ue.Owner != "unknown" || !errors.Is(err, errBoom) || !errors.Is(err, ErrUnsafe) {
		t.Errorf("got %#v", err)
	}
}
