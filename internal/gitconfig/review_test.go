package gitconfig

import (
	"errors"
	"math"
	"runtime"
	"strings"
	"testing"
)

// Whitespace before a continuation or a final backslash is kept, as git keeps it.
func TestWhitespaceBeforeContinuation(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"[core]\nworktree = /srv/x \\\n", "/srv/x "},
		{"[core]\nworktree = /srv/x \\", "/srv/x "},
		{"[core]\nworktree = /srv/x \\\n#c\n", "/srv/x "},
		{"[core]\nworktree = /srv/x \\\n \n", "/srv/x "},
		{"[core]\nworktree =]\r\\\n", "]\r"},
		{"[core]\nworktree = a \\\n b \\\n", "a  b "},
		{"[core]\nworktree = \\\n", ""},
	} {
		cfg, err := ParseBytes([]byte(tc.in), Limits{})
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if got, _ := cfg.Get("core.worktree"); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
	cfg, err := ParseBytes([]byte("[core]\nbare = true \\\n"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cfg.StrictBool("core.bare"); err == nil {
		t.Fatal(`"true " must not be a boolean`)
	}
}

// MaxBytes = MaxInt64 means "no limit", not "read nothing".
func TestMaxBytesMaxInt64(t *testing.T) {
	in := "[include]\npath = /etc/passwd\n[core]\nworktree = /\n"
	cfg, err := Parse(strings.NewReader(in), Limits{MaxBytes: math.MaxInt64})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Entries) != 2 || len(cfg.Includes) != 1 {
		t.Fatalf("entries=%d includes=%d, want 2 and 1", len(cfg.Entries), len(cfg.Includes))
	}
}

// Error text never carries more than a bounded excerpt; the struct keeps all.
func TestErrorTextIsBounded(t *testing.T) {
	big := strings.Repeat("\x01", 1<<20)
	cfg, err := ParseBytes([]byte("[core]\nbare = "+big+"\n"), Limits{MaxBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = cfg.StrictBool("core.bare")
	var ve *ValueError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v", err)
	}
	if len(ve.Value) != len(big) {
		t.Fatalf("struct value truncated: %d", len(ve.Value))
	}
	if n := len(err.Error()); n > 1024 {
		t.Fatalf("error text is %d bytes", n)
	}
	_, err = ParseBytes([]byte("["+strings.Repeat("a", 1<<20)+"_]\n"), Limits{MaxBytes: 2 << 20})
	if err == nil || len(err.Error()) > 1024 {
		t.Fatalf("syntax error text: %d bytes", len(err.Error()))
	}
}

func TestClipBoundary(t *testing.T) {
	at, over := strings.Repeat("x", maxQuoted), strings.Repeat("x", maxQuoted+1)
	if got := clip(at); got != at {
		t.Errorf("clip at the bound changed the text: %q", got)
	}
	if got := clip(over); got != at+"..." {
		t.Errorf("clip over the bound: %q", got)
	}
}

func TestChr(t *testing.T) {
	for c, want := range map[int]string{'a': `'a'`, 0xe9: "0xe9", eof: "end of input", 0x01: "0x01"} {
		if got := chr(c); got != want {
			t.Errorf("chr(%#x) = %s, want %s", c, got, want)
		}
	}
	if got := clip("é" + strings.Repeat("x", 200)); !strings.HasSuffix(got, "...") || len(got) > maxQuoted+4 {
		t.Errorf("clip: %q", got)
	}
}

func TestClipRunOfContinuationBytes(t *testing.T) {
	got := clip(strings.Repeat("\x80", 200))
	if len(got) < maxQuoted-3 {
		t.Errorf("clip of 200 continuation bytes kept %d bytes", len(got))
	}
}

func heapLive() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// A long header name is written once and must be held once: what a Config (and
// what Section) retain is bounded by the input plus a ceiling that does not
// depend on it, not by condition length times entry count.
func TestRetainedBytesBound(t *testing.T) {
	const n, big = 2000, 50000
	long := strings.Repeat("c", big)
	var keys strings.Builder
	for i := 0; i < n; i++ {
		keys.WriteString("\tk" + strings.Repeat("k", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)) + "\n")
	}
	for name, run := range map[string]func(in []byte) any{
		"includeif": func(in []byte) any {
			cfg, err := ParseBytes(in, Limits{})
			if err != nil || len(cfg.Includes) != n {
				t.Fatalf("includeif: %v, %d includes", err, len(cfg.Includes))
			}
			return cfg
		},
		"section": func(in []byte) any {
			cfg, err := ParseBytes(in, Limits{})
			if err != nil {
				t.Fatal(err)
			}
			s := cfg.Section("extensions")
			if len(s) == 0 {
				t.Fatal("empty section")
			}
			return []any{cfg, s}
		},
	} {
		var in string
		if name == "includeif" {
			in = "[includeIf \"" + long + "\"]\n" + strings.Repeat("\tpath\n", n)
		} else {
			in = "[extensions \"" + long + "\"]\n" + keys.String()
		}
		b := []byte(in)
		before := heapLive()
		keep := run(b)
		after := heapLive()
		runtime.KeepAlive(keep)
		var live uint64
		if after > before {
			live = after - before
		}
		// One copy of the long name per header is allowed; a copy per entry
		// would be n times that (about 100 MB here).
		bound := uint64(4*len(in) + 4<<20)
		t.Logf("%s: %d bytes in, %d bytes retained", name, len(in), live)
		if live > bound {
			t.Errorf("%s: retained %d bytes for %d bytes of input, bound %d", name, live, len(in), bound)
		}
	}
}

// Allocation stays within a fixed multiple of the input at the default bounds.
func TestAllocationBound(t *testing.T) {
	for name, in := range map[string]string{
		"entries":  strings.Repeat("a\n", 65536),
		"includes": "[include]\n" + strings.Repeat("path=x\n", 65000),
	} {
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		_, err := ParseBytes([]byte(in), Limits{})
		runtime.ReadMemStats(&m1)
		if err != nil && !errors.Is(err, ErrTooLarge) {
			t.Fatalf("%s: %v", name, err)
		}
		got := m1.TotalAlloc - m0.TotalAlloc
		const limit = 28 << 20
		t.Logf("%s: %d bytes in, %d bytes allocated", name, len(in), got)
		if got > limit {
			t.Errorf("%s: allocated %d bytes, bound %d", name, got, limit)
		}
	}
}
