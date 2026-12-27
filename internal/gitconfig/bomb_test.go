package gitconfig

import (
	"errors"
	"strings"
	"testing"
)

// The bomb tests assert a REFUSAL (ErrTooLarge) at the default bounds. CI runs
// them (-run Bomb) under GOMEMLIMIT and ulimit -v.

var errReadPastBound = errors.New("the parser kept reading an endless input")

// endless yields head once, then unit for ever, and counts what is taken. It
// fails far past the default bound, so that a parser which lost its bound fails
// the test instead of filling the memory of the machine that runs it.
type endless struct {
	head, unit string
	off        int
	read       int64
}

func (e *endless) Read(p []byte) (int, error) {
	if e.read > 16*DefaultMaxBytes {
		return 0, errReadPastBound
	}
	for i := range p {
		if e.off < len(e.head) {
			p[i] = e.head[e.off]
		} else {
			p[i] = e.unit[(e.off-len(e.head))%len(e.unit)]
		}
		e.off++
	}
	e.read += int64(len(p))
	return len(p), nil
}

// TestBombEndlessConfigIsRefused: whatever part of the grammar never ends, one
// byte past the default bound is read, and the file is refused.
func TestBombEndlessConfigIsRefused(t *testing.T) {
	for name, in := range map[string]*endless{
		"comment":      {unit: "#"},
		"blank lines":  {unit: "\n"},
		"section name": {head: "[", unit: "a"},
		"subsection":   {head: "[a \"", unit: "b"},
		"key":          {head: "[a]\n", unit: "k"},
		"value":        {head: "[a]\nk = ", unit: "v"},
		"continuation": {head: "[a]\nk = ", unit: "v\\\n"},
		"entries":      {head: "[a]\n", unit: "k\n"},
		"sections":     {unit: "[a]\n"},
		"includes":     {head: "[include]\n", unit: "path=x\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse(in, Limits{})
			if !errors.Is(err, ErrTooLarge) || cfg != nil {
				t.Fatalf("config returned: %t, err = %v; want no config and ErrTooLarge", cfg != nil, err)
			}
			if in.read != DefaultMaxBytes+1 {
				t.Errorf("read %d bytes, want %d", in.read, DefaultMaxBytes+1)
			}
		})
	}
}

// TestBombEntriesAreRefused: a file inside the byte bound with one variable
// more than the default entry bound is refused, and one at the bound is not.
func TestBombEntriesAreRefused(t *testing.T) {
	for name, unit := range map[string]string{"entries": "k\n", "includes": "path=x\n"} {
		t.Run(name, func(t *testing.T) {
			at := "[include]\n" + strings.Repeat(unit, DefaultMaxEntries)
			if len(at)+len(unit) > DefaultMaxBytes {
				t.Fatalf("%d bytes: the byte bound would answer first", len(at)+len(unit))
			}
			if _, err := ParseBytes([]byte(at), Limits{}); err != nil {
				t.Errorf("at the bound: %v", err)
			}
			cfg, err := ParseBytes([]byte(at+unit), Limits{})
			if !errors.Is(err, ErrTooLarge) || cfg != nil {
				t.Errorf("one over: config returned: %t, err = %v; want no config and ErrTooLarge", cfg != nil, err)
			}
		})
	}
}
