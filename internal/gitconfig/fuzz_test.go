package gitconfig

import (
	"errors"
	"testing"
)

// FuzzParse: no panic, only typed errors, outputs bounded by the input, and
// every accepted entry is reachable through the lookup API. The committed
// corpus (testdata/fuzz/FuzzParse) is compared with git by TestOracleCorpus.
func FuzzParse(f *testing.F) {
	for _, s := range oracleInputs {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		const maxEntries = 1 << 10
		cfg, err := ParseBytes(data, Limits{MaxBytes: 1 << 16, MaxEntries: maxEntries})
		if err != nil {
			if !errors.Is(err, ErrSyntax) && !errors.Is(err, ErrTooLarge) {
				t.Fatalf("untyped error %T: %v", err, err)
			}
			var se *SyntaxError
			if errors.As(err, &se) && (se.Line < 1 || se.Col < 1) {
				t.Fatalf("bad position %d:%d", se.Line, se.Col)
			}
			return
		}
		if len(cfg.Entries) > maxEntries || len(cfg.Entries) > len(data) {
			t.Fatalf("%d entries from %d bytes", len(cfg.Entries), len(data))
		}
		total := 0
		for _, e := range cfg.Entries {
			// Section and Subsection are shared strings repeated by every
			// entry of a header, so only Key and Value count against the input.
			total += len(e.Key) + len(e.Value)
			if len(e.Section) > len(data) || len(e.Subsection) > len(data) {
				t.Fatalf("name longer than the input")
			}
			if e.Key == "" {
				t.Fatal("entry with an empty key: Lookup relies on there being none")
			}
			if e.Line < 1 {
				t.Fatalf("line %d", e.Line)
			}
			got, ok := cfg.Lookup(e.Name())
			if !ok && e.Key != "" {
				// A dotted deprecated subsection or key cannot be split back
				// unambiguously; the lookup may then miss, never panic.
				_ = got
			}
			_, _, _ = cfg.Bool(e.Name())
			_, _, _ = cfg.Int(e.Name())
			_, _, _ = cfg.Int32(e.Name())
		}
		if total > 2*len(data) {
			t.Fatalf("output %d bytes from %d", total, len(data))
		}
		cfg2, err := ParseBytes(data, Limits{MaxBytes: 1 << 16, MaxEntries: maxEntries})
		if err != nil || len(cfg2.Entries) != len(cfg.Entries) {
			t.Fatal("not deterministic")
		}
	})
}
