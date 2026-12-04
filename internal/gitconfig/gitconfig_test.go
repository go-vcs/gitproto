package gitconfig

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

type want struct {
	name, value string
	hasValue    bool
}

func TestParseTable(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []want
	}{
		{"simple", "[core]\n\tbare = true\n", []want{{"core.bare", "true", true}}},
		{"bare key", "[core]\n\tbare\n", []want{{"core.bare", "", false}}},
		{"empty value", "[core]\nbare =\n", []want{{"core.bare", "", true}}},
		{"case", "[CoRe]\nBaRe = x\n", []want{{"core.bare", "x", true}}},
		{"subsection case kept", "[remote \"Origin\"]\nurl = u\n", []want{{"remote.Origin.url", "u", true}}},
		{"deprecated subsection lowered", "[remote.Origin]\nurl = u\n", []want{{"remote.origin.url", "u", true}}},
		{"empty subsection", "[a \"\"]\nk = 1\n", []want{{"a..k", "1", true}}},
		{"subsection escapes", "[a \"x\\\"y\\\\z\\q\"]\nk=1\n", []want{{"a.x\"y\\zq.k", "1", true}}},
		{"same line", "[a] k = v\n", []want{{"a.k", "v", true}}},
		{"comments", "# c\n; c\n[a] # c\nk = v # c\nj = \"v # x\" ; c\n", []want{{"a.k", "v", true}, {"a.j", "v # x", true}}},
		{"escapes", "[a]\nk = \"a\\tb\\nc\\bd\\\"e\\\\f\"\n", []want{{"a.k", "a\tb\nc\bd\"e\\f", true}}},
		{"continuation", "[a]\nk = one \\\n  two\n", []want{{"a.k", "one   two", true}}},
		{"crlf", "[a]\r\nk = v\r\nj = x\\\r\ny\r\n", []want{{"a.k", "v", true}, {"a.j", "xy", true}}},
		{"quotes keep space", "[a]\nk = \"  p  \"\n", []want{{"a.k", "  p  ", true}}},
		{"internal space", "[a]\nk = a    b\n", []want{{"a.k", "a    b", true}}},
		{"trailing space dropped", "[a]\nk = a   \n", []want{{"a.k", "a", true}}},
		{"bom", "\xef\xbb\xbf[a]\nk = v\n", []want{{"a.k", "v", true}}},
		{"variable before section", "k = v\n", []want{{"k", "v", true}}},
		{"tab kept inside a value", "[a]\nk = x\t\ty\n", []want{{"a.k", "x\t\ty", true}}},
		{"lone backslash at eof", "[a]\nk = v\\", []want{{"a.k", "v", true}}},
		{"no final newline", "[a]\nk = v", []want{{"a.k", "v", true}}},
		{"repeat", "[a]\nk = 1\nk = 2\n", []want{{"a.k", "1", true}, {"a.k", "2", true}}},
		{"empty", "", nil},
		{"only comments", "# a\n\n   \n; b\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := ParseBytes([]byte(c.in), Limits{})
			if err != nil {
				t.Fatal(err)
			}
			var got []want
			for _, e := range cfg.Entries {
				got = append(got, want{e.Name(), e.Value, e.HasValue})
			}
			if fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestSyntaxErrors(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		line, col int
	}{
		{"empty section name", "[]\n", 1, 2},
		{"digit first", "[a]\n1k = v\n", 2, 1},
		{"unterminated header", "[a\nk=v\n", 1, 3},
		{"bad section char", "[a_b]\n", 1, 3},
		{"missing quote", "[a b]\n", 1, 4},
		{"unterminated subsection", "[a \"b\n", 1, 6},
		{"junk after subsection", "[a \"b\"x]\n", 1, 7},
		{"bad escape", "[a]\nk = \\q\n", 2, 6},
		{"unterminated quote", "[a]\nk = \"v\n", 2, 7},
		{"quote then backslash at eof", "[a]\nk = \"v\\", 2, 8},
		{"junk after name", "[a]\nk # c\n", 2, 3},
		{"nul in value", "[a]\nk = a\x00b\n", 2, 6},
		{"nul in comment", "# \x00\n", 1, 3},
		{"nul in subsection", "[a \"\x00\"]\n", 1, 5},
		{"bad first char", "=\n", 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseBytes([]byte(c.in), Limits{})
			var se *SyntaxError
			if !errors.Is(err, ErrSyntax) || !errors.As(err, &se) {
				t.Fatalf("err = %v, want a *SyntaxError", err)
			}
			if se.Line != c.line || se.Col != c.col {
				t.Fatalf("position %d:%d, want %d:%d (%v)", se.Line, se.Col, c.line, c.col, err)
			}
		})
	}
}

func TestBounds(t *testing.T) {
	big := "[a]\nk = " + strings.Repeat("x", 100) + "\n"
	if _, err := Parse(strings.NewReader(big), Limits{MaxBytes: 50}); !errors.Is(err, ErrTooLarge) || !errors.Is(err, packfile.ErrLimit) {
		t.Fatalf("err = %v, want ErrTooLarge (a packfile.ErrLimit)", err)
	}
	exact := "[a]\nk=1\n"
	if _, err := Parse(strings.NewReader(exact), Limits{MaxBytes: int64(len(exact))}); err != nil {
		t.Fatalf("exactly at the bound: %v", err)
	}
	if _, err := Parse(strings.NewReader(exact+"#"), Limits{MaxBytes: int64(len(exact))}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("one over the bound: %v", err)
	}
	// The default bound is 1 MiB; a reader that never ends is cut at the bound.
	if _, err := Parse(zeros{}, Limits{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("endless reader: %v", err)
	}
	many := "[a]\n" + strings.Repeat("k\n", 11)
	if _, err := ParseBytes([]byte(many), Limits{MaxEntries: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too many entries: %v", err)
	}
	if _, err := ParseBytes([]byte(many), Limits{MaxEntries: 11}); err != nil {
		t.Fatalf("entries at the bound: %v", err)
	}
	if _, err := ParseBytes(make([]byte, 100), Limits{MaxBytes: 99}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("ParseBytes over the bound: %v", err)
	}
	if _, err := Parse(errReader{}, Limits{}); !errors.Is(err, errBoom) {
		t.Fatalf("read error: %v", err)
	}
}

var errBoom = errors.New("boom")

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errBoom }

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '#'
	}
	return len(p), nil
}

func TestIncludesDetected(t *testing.T) {
	in := "[include]\n\tpath = a.inc\n[includeIf \"gitdir:/x/\"]\n\tpath = b.inc\n" +
		"[INCLUDE]\npath\n[include \"x\"]\npath = not-an-include\n[includeif]\npath = no-subsection\n"
	cfg, err := ParseBytes([]byte(in), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Includes) != 3 {
		t.Fatalf("includes = %+v", cfg.Includes)
	}
	a, b, c := cfg.Includes[0], cfg.Includes[1], cfg.Includes[2]
	if a.Name() != "include.path" || a.Value != "a.inc" || a.Conditional || a.Line != 2 {
		t.Fatalf("a = %+v", a)
	}
	if b.Name() != "includeif.gitdir:/x/.path" || b.Condition != "gitdir:/x/" || !b.Conditional || b.Line != 4 {
		t.Fatalf("b = %+v", b)
	}
	if c.Name() != "include.path" || c.Value != "" || c.Line != 6 {
		t.Fatalf("c = %+v", c)
	}
}

func TestLookupCaseRules(t *testing.T) {
	cfg, err := ParseBytes([]byte("[Core]\nBare = true\n[remote \"Origin\"]\nURL = u\n[extensions]\nObjectFormat = sha1\nnoop\n"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"core.bare", "CORE.BARE", "Core.Bare"} {
		if v, ok := cfg.Get(n); !ok || v != "true" {
			t.Errorf("Get(%q) = %q, %v", n, v, ok)
		}
	}
	if v, ok := cfg.Get("remote.Origin.url"); !ok || v != "u" {
		t.Errorf("subsection exact: %q %v", v, ok)
	}
	if _, ok := cfg.Get("remote.origin.url"); ok {
		t.Error("subsection must be case-sensitive")
	}
	if _, ok := cfg.Get("remote.url"); ok {
		t.Error("a name without subsection must not match one with")
	}
	if _, ok := cfg.Get("core.Origin.bare"); ok {
		t.Error("a subsection must not match a name without")
	}
	for _, bad := range []string{"", "core", ".bare", "core.", "a.b.", "nodots"} {
		if _, ok := cfg.Lookup(bad); ok {
			t.Errorf("Lookup(%q) found something", bad)
		}
		if cfg.All(bad) != nil {
			t.Errorf("All(%q) not nil", bad)
		}
	}
	ext := cfg.Section("EXTENSIONS")
	if len(ext) != 2 || ext[0].Key != "objectformat" || ext[0].Value != "sha1" || ext[1].Key != "noop" || ext[1].HasValue {
		t.Errorf("Section = %+v", ext)
	}
	if r := cfg.Section("remote"); len(r) != 1 || r[0].Name() != "remote.Origin.url" || r[0].Value != "u" {
		t.Errorf("Section must keep entries with a subsection: %+v", r)
	}
	cfg2, _ := ParseBytes([]byte("[a]\nk=1\nk=2\n"), Limits{})
	if v, _ := cfg2.Get("a.k"); v != "2" {
		t.Errorf("last one must win, got %q", v)
	}
	if got := cfg2.All("a.k"); len(got) != 2 || got[0].Value != "1" {
		t.Errorf("All = %+v", got)
	}
}

func TestSectionSeesSubsections(t *testing.T) {
	for _, in := range []string{"[extensions \"x\"]\nbogus = 1\n", "[extensions.x]\nbogus = 1\n"} {
		cfg, err := ParseBytes([]byte(in), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if s := cfg.Section("extensions"); len(s) != 1 || s[0].Subsection != "x" || s[0].Key != "bogus" || s[0].Value != "1" {
			t.Errorf("%q: Section = %+v", in, s)
		}
	}
}

func TestDottedHeaderWithSubsection(t *testing.T) {
	for _, in := range []string{"[a.b \"c\"]\nk=1\n", "[a \"b.c\"]\nk=1\n", "[a\r\"b.c\"]\nk=1\n", "[a \r\t\"b.c\"]\nk=1\n"} {
		cfg, err := ParseBytes([]byte(in), Limits{})
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if v, ok := cfg.Get("a.b.c.k"); !ok || v != "1" {
			t.Errorf("%q: Get = %q %v", in, v, ok)
		}
	}
}

func TestStrictReaders(t *testing.T) {
	cfg, err := ParseBytes([]byte("[a]\nv = x\nv = 0\nb = maybe\nb = true\nw\nw = /x\nok = 1\nok = 2\nbare\n[c]\nn = 3\nn = 4\nflag = no\nflag = yes\ns = p\ns = q\n"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	// The lenient readers see only the last occurrence.
	if v, _, err := cfg.Int32("a.v"); err != nil || v != 0 {
		t.Errorf("Int32 = %d, %v", v, err)
	}
	var ve *ValueError
	if _, set, err := cfg.StrictInt32("a.v"); !set || !errors.Is(err, ErrValue) || !errors.As(err, &ve) || ve.Line != 2 || ve.Want != "int32" {
		t.Errorf("StrictInt32 = %v %v", set, err)
	}
	if _, set, err := cfg.StrictBool("a.b"); !set || !errors.Is(err, ErrValue) || !errors.As(err, &ve) || ve.Line != 4 || ve.Want != "bool" {
		t.Errorf("StrictBool = %v %v", set, err)
	}
	if v, set, err := cfg.StrictInt32("a.ok"); err != nil || !set || v != 2 {
		t.Errorf("StrictInt32 ok = %d %v %v", v, set, err)
	}
	if v, set, err := cfg.StrictInt32("c.n"); err != nil || !set || v != 4 {
		t.Errorf("StrictInt32 c.n = %d %v %v", v, set, err)
	}
	if v, set, err := cfg.StrictBool("c.flag"); err != nil || !set || !v {
		t.Errorf("StrictBool c.flag = %v %v %v", v, set, err)
	}
	if v, set, err := cfg.StrictBool("c.none"); err != nil || set || v {
		t.Errorf("StrictBool absent = %v %v %v", v, set, err)
	}
	if v, set, err := cfg.StrictInt32("c.none"); err != nil || set || v != 0 {
		t.Errorf("StrictInt32 absent = %v %v %v", v, set, err)
	}
	if _, set, err := cfg.StrictInt32("a.bare"); !set || !errors.Is(err, ErrValue) {
		t.Errorf("StrictInt32 bare = %v %v", set, err)
	}
	if _, set, err := cfg.StrictInt32("a.b"); !set || !errors.Is(err, ErrValue) || !errors.As(err, &ve) || ve.Range {
		t.Errorf("StrictInt32 non-number = %v %v", set, err)
	}
	if _, set, err := cfg.StrictInt32("a.big"); set || err != nil {
		t.Errorf("StrictInt32 absent = %v %v", set, err)
	}
	big, _ := ParseBytes([]byte("[a]\nbig = 2147483648\n"), Limits{})
	if _, _, err := big.StrictInt32("a.big"); !errors.As(err, &ve) || !ve.Range {
		t.Errorf("StrictInt32 range = %v", err)
	}
	// String: a bare name is a missing value, even before a later value.
	_, set, err := cfg.String("a.w")
	if !set || !errors.Is(err, ErrMissingValue) || !errors.Is(err, ErrValue) || !errors.As(err, &ve) || ve.Line != 6 || !strings.Contains(err.Error(), "missing value for a.w") {
		t.Errorf("String bare = %v %v", set, err)
	}
	if v, set, err := cfg.String("c.s"); err != nil || !set || v != "q" {
		t.Errorf("String = %q %v %v", v, set, err)
	}
	if v, set, err := cfg.String("c.none"); err != nil || set || v != "" {
		t.Errorf("String absent = %q %v %v", v, set, err)
	}
	if errors.Is(&ValueError{}, ErrMissingValue) || !errors.Is(&ValueError{}, ErrValue) {
		t.Error("only a Missing ValueError matches ErrMissingValue")
	}
	if all := cfg.All("a.w"); len(all) != 2 || all[0].HasValue || !all[1].HasValue {
		t.Error("Lookup must tell a bare name from an empty value")
	}
}

func TestBool(t *testing.T) {
	cases := []struct {
		in      string
		v, bad  bool
		isBare  bool
		comment string
	}{
		{"true", true, false, false, ""}, {"TRUE", true, false, false, ""}, {"Yes", true, false, false, ""},
		{"on", true, false, false, ""}, {"1", true, false, false, ""}, {"2", true, false, false, "any non-zero int"},
		{"false", false, false, false, ""}, {"No", false, false, false, ""}, {"OFF", false, false, false, ""},
		{"0", false, false, false, ""}, {"", false, false, false, "empty is false"},
		{"010", true, false, false, "octal 8"}, {"0x0", false, false, false, ""}, {"1k", true, false, false, "suffix"},
		{"2147483647", true, false, false, ""}, {"2147483648", false, true, false, "over C int"},
		{"-2147483648", true, false, false, ""}, {"-2147483649", false, true, false, ""},
		{"maybe", false, true, false, ""}, {"tru", false, true, false, ""},
		{"", true, false, true, "bare name is true"},
	}
	for _, c := range cases {
		line := "k = " + c.in
		if c.isBare {
			line = "k"
		}
		cfg, err := ParseBytes([]byte("[a]\n"+line+"\n"), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		v, set, err := cfg.Bool("a.k")
		if !set {
			t.Fatalf("%q not set", c.in)
		}
		if c.bad {
			var ve *ValueError
			if !errors.Is(err, ErrValue) || !errors.As(err, &ve) || ve.Want != "bool" || ve.Line != 2 {
				t.Errorf("Bool(%q): err = %v", c.in, err)
			}
			continue
		}
		if err != nil || v != c.v {
			t.Errorf("Bool(%q) = %v, %v; want %v (%s)", c.in, v, err, c.v, c.comment)
		}
	}
	cfg, _ := ParseBytes([]byte("[a]\n"), Limits{})
	if _, set, err := cfg.Bool("a.k"); set || err != nil {
		t.Errorf("absent: set=%v err=%v", set, err)
	}
}

func TestInt(t *testing.T) {
	cases := []struct {
		in   string
		v    int64
		bad  bool
		rng  bool
		note string
	}{
		{"0", 0, false, false, ""}, {"1", 1, false, false, ""}, {"-1", -1, false, false, ""}, {"+7", 7, false, false, ""},
		{"010", 8, false, false, "octal"}, {"0x10", 16, false, false, "hex"}, {"0X1f", 31, false, false, ""},
		{" 5", 5, false, false, "leading space"}, {"5 ", 0, true, false, "trailing space"},
		{"1k", 1024, false, false, ""}, {"1K", 1024, false, false, ""}, {"2m", 2 << 20, false, false, ""},
		{"3G", 3 << 30, false, false, ""}, {"-1k", -1024, false, false, ""}, {"0x10k", 16384, false, false, ""},
		{"1t", 0, true, false, "no t unit"}, {"1kb", 0, true, false, ""}, {"k", 0, true, false, ""},
		{"", 0, true, false, "empty"}, {"0x", 0, true, false, "no digits after 0x"}, {"08", 0, true, false, "bad octal digit"},
		{"abc", 0, true, false, ""}, {"-", 0, true, false, ""},
		{"9223372036854775807", math.MaxInt64, false, false, ""},
		{"-9223372036854775808", math.MinInt64, false, false, ""},
		{"9223372036854775808", 0, true, true, "overflow"},
		{"-9223372036854775809", 0, true, true, ""},
		{"99999999999999999999999", 0, true, true, "overflow of the accumulator"},
		{"18446744073709551616", 0, true, true, "2^64: the accumulator wraps to a small value"},
		{"18446744073709551617", 0, true, true, ""},
		{"-18446744073709551616", 0, true, true, ""},
		{"9223372036854775807k", 0, true, true, "unit overflow"},
		{"8388608g", 1 << 53, false, false, ""},
		{"8589934592g", 0, true, true, "2^33 * 2^30 overflows"},
		{"-8589934592g", math.MinInt64, false, false, "exactly -2^63"},
		{"8589934592g ", 0, true, false, ""},
	}
	for _, c := range cases {
		cfg, err := ParseBytes([]byte("[a]\nk = \""+c.in+"\"\n"), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		v, _, err := cfg.Int("a.k")
		if c.bad {
			var ve *ValueError
			if !errors.Is(err, ErrValue) || !errors.As(err, &ve) || ve.Range != c.rng {
				t.Errorf("Int(%q) = %d, %v; want a bad value (range=%v) %s", c.in, v, err, c.rng, c.note)
			}
			continue
		}
		if err != nil || v != c.v {
			t.Errorf("Int(%q) = %d, %v; want %d", c.in, v, err, c.v)
		}
	}
	cfg, _ := ParseBytes([]byte("[a]\nk\n"), Limits{})
	if _, set, err := cfg.Int("a.k"); !set || !errors.Is(err, ErrValue) {
		t.Errorf("bare int: set=%v err=%v", set, err)
	}
	if _, set, err := cfg.Int("a.none"); set || err != nil {
		t.Errorf("absent int: set=%v err=%v", set, err)
	}
}

// 32-bit overflow: the C int bound is applied after the unit, in 64-bit
// arithmetic, so it behaves the same on linux/386.
func TestInt32(t *testing.T) {
	cases := []struct {
		in  string
		v   int32
		bad bool
	}{
		{"1", 1, false}, {"2147483647", math.MaxInt32, false}, {"-2147483648", math.MinInt32, false},
		{"2147483648", 0, true}, {"-2147483649", 0, true}, {"2097151k", 2097151 << 10, false},
		{"2097152k", 0, true}, {"2g", 0, true}, {"1g", 1 << 30, false}, {"-2g", math.MinInt32, false},
		{"4294967296", 0, true}, {"4294967297", 0, true}, {"0x100000000", 0, true},
	}
	for _, c := range cases {
		cfg, err := ParseBytes([]byte("[core]\nrepositoryformatversion = "+c.in+"\n"), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		v, set, err := cfg.Int32("core.repositoryFormatVersion")
		if !set {
			t.Fatal("not set")
		}
		if c.bad {
			if !errors.Is(err, ErrValue) {
				t.Errorf("Int32(%q) = %d, %v; want ErrValue", c.in, v, err)
			}
			continue
		}
		if err != nil || v != c.v {
			t.Errorf("Int32(%q) = %d, %v; want %d", c.in, v, err, c.v)
		}
	}
	cfg, _ := ParseBytes([]byte("[a]\n"), Limits{})
	if _, set, err := cfg.Int32("a.k"); set || err != nil {
		t.Errorf("absent: %v %v", set, err)
	}
}

func TestStandaloneParsers(t *testing.T) {
	if v, err := ParseBool("", false); err != nil || !v {
		t.Error("bare bool")
	}
	if _, err := ParseBool("x", true); !errors.Is(err, ErrValue) {
		t.Error("bad bool")
	}
	if n, err := ParseInt("2k", true); err != nil || n != 2048 {
		t.Error("ParseInt")
	}
	if _, err := ParseInt("", false); !errors.Is(err, ErrValue) {
		t.Error("bare int")
	}
	if _, err := ParseInt("5", false); !errors.Is(err, ErrValue) {
		t.Error("a bare name is never a number, whatever its stored value")
	}
}

func TestSplitName(t *testing.T) {
	cases := []struct {
		in         string
		sec, sub   string
		hasSub, ok bool
		key        string
	}{
		{"core.bare", "core", "", false, true, "bare"},
		{"Core.Bare", "core", "", false, true, "bare"},
		{"remote.Origin.URL", "remote", "Origin", true, true, "url"},
		{"a.b.c.d", "a", "b.c", true, true, "d"},
		{"", "", "", false, false, ""},
		{"a", "", "", false, false, ""},
		{".k", "", "", false, false, ""},
		{"a.", "", "", false, false, ""},
		{"a.b.", "", "", false, false, ""},
		{"..", "", "", false, false, ""},
	}
	for _, c := range cases {
		sec, sub, hasSub, key, ok := splitName(c.in)
		if sec != c.sec || sub != c.sub || hasSub != c.hasSub || key != c.key || ok != c.ok {
			t.Errorf("splitName(%q) = %q %q %v %q %v", c.in, sec, sub, hasSub, key, ok)
		}
	}
}

// A malformed name never matches, in particular not the entry that precedes
// every header (empty section), which ".k" would otherwise address.
func TestMalformedNamesNeverMatch(t *testing.T) {
	cfg, err := ParseBytes([]byte("k = v\n[a]\nk = w\n"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{".k", "k", "", "a.", "a"} {
		if e, ok := cfg.Lookup(n); ok {
			t.Errorf("Lookup(%q) = %+v", n, e)
		}
		if got := cfg.All(n); len(got) != 0 {
			t.Errorf("All(%q) = %+v", n, got)
		}
	}
}

func TestSubsectionBackslashErrors(t *testing.T) {
	for _, in := range []string{"[a \"\\", "[a \"\\\n\"]\n", "[a \"\\\x00\"]\n"} {
		_, err := ParseBytes([]byte(in), Limits{})
		var se *SyntaxError
		if !errors.As(err, &se) || se.Line != 1 || se.Col != 6 {
			t.Errorf("%q: %v, want a syntax error at 1:6", in, err)
		}
	}
}

func TestErrorTexts(t *testing.T) {
	_, err := ParseBytes([]byte("[a]\nk = \\q\n"), Limits{})
	if !strings.Contains(err.Error(), "line 2, column 6") {
		t.Errorf("syntax error text: %v", err)
	}
	cfg, _ := ParseBytes([]byte("[a]\nk = x\n"), Limits{})
	_, _, err = cfg.Int("a.k")
	if !strings.Contains(err.Error(), "bad int value") || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("value error text: %v", err)
	}
	cfg, _ = ParseBytes([]byte("[a]\nk = 99999999999999999999\n"), Limits{})
	_, _, err = cfg.Int("a.k")
	if !strings.Contains(err.Error(), "out of range") {
		t.Errorf("range error text: %v", err)
	}
}

func TestParseReaderMatchesBytes(t *testing.T) {
	in := []byte("[a]\nk = v\n")
	c1, err1 := Parse(bytes.NewReader(in), Limits{})
	c2, err2 := ParseBytes(in, Limits{})
	if err1 != nil || err2 != nil || fmt.Sprint(c1) != fmt.Sprint(c2) {
		t.Fatal("Parse and ParseBytes disagree")
	}
}
