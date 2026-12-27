package gitconfig

import (
	"iter"
	"math"
	"strings"
)

// splitName splits "section.key" or "section.subsection.key": the section is
// up to the first dot, the key after the last, the subsection between them.
// The section and key are lower-cased; the subsection is not.
func splitName(name string) (section, sub string, hasSub bool, key string, ok bool) {
	first := strings.IndexByte(name, '.')
	last := strings.LastIndexByte(name, '.')
	if first <= 0 || last == len(name)-1 {
		return "", "", false, "", false
	}
	section = strings.ToLower(name[:first])
	key = strings.ToLower(name[last+1:])
	if first < last {
		sub, hasSub = name[first+1:last], true
	}
	return section, sub, hasSub, key, true
}

// Lookup returns the last entry named name (git's "last one wins"). Section
// and key are case-insensitive, the subsection is case-sensitive.
func (c *Config) Lookup(name string) (Entry, bool) {
	// A malformed name yields an empty key, which no entry has (the parser
	// never produces one), so it matches nothing.
	section, sub, hasSub, key, _ := splitName(name)
	for i := len(c.Entries) - 1; i >= 0; i-- {
		e := &c.Entries[i]
		if e.Key == key && e.Section == section && e.HasSubsection == hasSub && e.Subsection == sub {
			return *e, true
		}
	}
	return Entry{}, false
}

// matching yields every entry named name, in file order, without copying one.
//
// The entries under one header share the storage of its subsection, so after a
// match sub becomes that shared string: comparing a string with itself is a
// pointer check, where comparing the caller's copy with the file's, once per
// entry, took 1.5 s for a subsection filling most of a 1 MiB file
// (BenchmarkLongSubsection). A name as long as the file's subsection and
// different only near its end still pays that: it never matches.
func (c *Config) matching(name string) iter.Seq[*Entry] {
	return func(yield func(*Entry) bool) {
		section, sub, hasSub, key, _ := splitName(name) // see Lookup
		for i := range c.Entries {
			e := &c.Entries[i]
			if e.Key == key && e.Section == section && e.HasSubsection == hasSub && e.Subsection == sub {
				sub = e.Subsection
				if !yield(e) {
					return
				}
			}
		}
	}
}

// All returns every entry named name, in file order. The slice is a copy, of
// up to len(Entries) entries.
func (c *Config) All(name string) []Entry {
	var out []Entry
	for e := range c.matching(name) {
		out = append(out, *e)
	}
	return out
}

// Section returns every entry of one section, subsections included, in file
// order ([extensions "x"] bogus and [extensions.x] bogus are both the entry
// extensions.x.bogus, as git names them: see Entry.Name). No entry is left out,
// so an unknown extension is never invisible. The entries share their strings
// with the Config; nothing is concatenated, so the result is at most
// len(Entries) * sizeof(Entry) however long the subsections are.
func (c *Config) Section(section string) []Entry {
	section = strings.ToLower(section)
	var out []Entry
	for _, e := range c.Entries {
		if e.Section == section {
			out = append(out, e)
		}
	}
	return out
}

// Get returns the value of the last entry named name. A bare `name` is set
// with the value "": use Lookup (HasValue) or String to tell it from `name =`.
func (c *Config) Get(name string) (value string, set bool) {
	e, ok := c.Lookup(name)
	return e.Value, ok
}

// String reads name as a string the way git's repository setup does: every
// occurrence must have a value, so a bare `name` (even an earlier one, which a
// later value does not hide) is a *ValueError matching ErrMissingValue. set is
// false when name is absent.
func (c *Config) String(name string) (v string, set bool, err error) {
	for e := range c.matching(name) {
		if !e.HasValue {
			return "", true, &ValueError{Name: name, Want: "string", Line: e.Line, Missing: true}
		}
		v, set = e.Value, true
	}
	return v, set, nil
}

// StrictBool is Bool for repository discovery: git fails on ANY occurrence
// that is not a boolean, not just the last, so every one is checked.
func (c *Config) StrictBool(name string) (v, set bool, err error) {
	for e := range c.matching(name) {
		if v, err = ParseBool(e.Value, e.HasValue); err != nil {
			return false, true, &ValueError{Name: name, Value: e.Value, Want: "bool", Line: e.Line}
		}
		set = true
	}
	return v, set, nil
}

// StrictInt32 is Int32 for repository discovery: every occurrence must be a
// valid C int, as in git's repository setup.
func (c *Config) StrictInt32(name string) (v int32, set bool, err error) {
	for e := range c.matching(name) {
		n, rng, bad := parseSigned(e.Value, e.HasValue, math.MaxInt32)
		if bad {
			return 0, true, &ValueError{Name: name, Value: e.Value, Want: "int32", Line: e.Line, Range: rng}
		}
		v, set = int32(n), true
	}
	return v, set, nil
}

// Bool reads name as git does: a bare name is true; yes, on, true are true
// and no, off, false and "" are false (any case); otherwise an integer in the
// range of a C int, true when not zero. set is false when name is absent.
func (c *Config) Bool(name string) (v, set bool, err error) {
	e, ok := c.Lookup(name)
	if !ok {
		return false, false, nil
	}
	v, err = ParseBool(e.Value, e.HasValue)
	if err != nil {
		return false, true, &ValueError{Name: name, Value: e.Value, Want: "bool", Line: e.Line}
	}
	return v, true, nil
}

// Int reads name as `git config --type=int`: a 64-bit integer, decimal, hex
// (0x) or octal (leading 0), with an optional k, m or g suffix (any case),
// out-of-range refused. A bare name is an error.
func (c *Config) Int(name string) (v int64, set bool, err error) {
	return c.intN(name, math.MaxInt64, "int")
}

// Int32 reads name as git reads core.repositoryFormatVersion: the same
// syntax as Int, limited to the range of a C int.
func (c *Config) Int32(name string) (v int32, set bool, err error) {
	n, set, err := c.intN(name, math.MaxInt32, "int32")
	return int32(n), set, err
}

func (c *Config) intN(name string, max int64, want string) (int64, bool, error) {
	e, ok := c.Lookup(name)
	if !ok {
		return 0, false, nil
	}
	n, rng, perr := parseSigned(e.Value, e.HasValue, max)
	if perr {
		return 0, true, &ValueError{Name: name, Value: e.Value, Want: want, Line: e.Line, Range: rng}
	}
	return n, true, nil
}

// ParseBool is git's boolean value parser; hasValue is false for a bare name.
func ParseBool(value string, hasValue bool) (bool, error) {
	if !hasValue {
		return true, nil
	}
	switch strings.ToLower(value) {
	case "yes", "on", "true":
		return true, nil
	case "no", "off", "false", "":
		return false, nil
	}
	n, _, bad := parseSigned(value, true, math.MaxInt32)
	if bad {
		return false, ErrValue
	}
	return n != 0, nil
}

// ParseInt is git's integer value parser (int64 range).
func ParseInt(value string, hasValue bool) (int64, error) {
	n, _, bad := parseSigned(value, hasValue, math.MaxInt64)
	if bad {
		return 0, ErrValue
	}
	return n, nil
}

// parseSigned is strtoimax(base 0) plus a unit suffix, within [-max-1, max].
func parseSigned(s string, hasValue bool, max int64) (n int64, rng, bad bool) {
	if !hasValue || s == "" {
		return 0, false, true
	}
	i := 0
	for i < len(s) && strings.IndexByte(" \t\n\v\f\r", s[i]) >= 0 {
		i++
	}
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	base := uint64(10)
	switch {
	case i+1 < len(s) && s[i] == '0' && (s[i+1] == 'x' || s[i+1] == 'X') && i+2 < len(s) && hexVal(s[i+2]) >= 0:
		base, i = 16, i+2
	case i < len(s) && s[i] == '0':
		base = 8
	}
	start := i
	var mag uint64
	over := false
	for ; i < len(s); i++ {
		d := hexVal(s[i])
		if d < 0 || uint64(d) >= base {
			break
		}
		if mag > (math.MaxUint64-uint64(d))/base {
			over = true
		} else {
			mag = mag*base + uint64(d)
		}
	}
	if i == start {
		return 0, false, true
	}
	factor := uint64(1)
	if i < len(s) {
		switch s[i] {
		case 'k', 'K':
			factor = 1 << 10
		case 'm', 'M':
			factor = 1 << 20
		case 'g', 'G':
			factor = 1 << 30
		default:
			return 0, false, true
		}
		if i+1 != len(s) {
			return 0, false, true
		}
	}
	if over {
		return 0, true, true
	}
	limit := uint64(max) // largest magnitude of a positive result
	if neg {
		limit++ // -max-1
	}
	if mag > limit/factor {
		return 0, true, true
	}
	mag *= factor
	if neg {
		return int64(-mag), false, false // wraps correctly for mag == 1<<63
	}
	return int64(mag), false, false
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}
