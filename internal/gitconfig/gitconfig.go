// Package gitconfig is a bounded parser for the git configuration file syntax
// (git-config(1), "CONFIGURATION FILE"), written from the documentation and
// checked against `git config --list` as a black box.
//
// It exists for repository discovery, where the config file belongs to whoever
// wrote the repository: the input is bounded, nothing is followed (an include
// is only reported), and one parser answers every question about the file so
// that two ad-hoc scanners cannot disagree about it.
//
// Differences from git, all in the refusing direction: a NUL byte anywhere is
// a syntax error (git silently truncates the value at it), and a file with
// more than Limits.MaxEntries variables is refused.
package gitconfig

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-vcs/gitproto/packfile"
)

// Default bounds. MaxBytes is the repository config bound used by odb and the
// refs reader (1 MiB).
const (
	DefaultMaxBytes   = 1 << 20
	DefaultMaxEntries = 1 << 16
)

var (
	// ErrTooLarge reports an input over Limits.MaxBytes or a file with more
	// than Limits.MaxEntries variables. It is a packfile.ErrLimit.
	ErrTooLarge = fmt.Errorf("gitconfig: %w", packfile.ErrLimit)
	// ErrSyntax matches every *SyntaxError.
	ErrSyntax = errors.New("gitconfig: syntax error")
	// ErrValue matches every *ValueError: a value that is not a boolean or an
	// integer, or an integer out of range.
	ErrValue = errors.New("gitconfig: bad value")
)

// Limits bounds a parse; a zero field means the default.
type Limits struct {
	MaxBytes   int64
	MaxEntries int
}

// SyntaxError locates a malformed line (1-based line and byte column).
type SyntaxError struct {
	Line, Col int
	Msg       string
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("gitconfig: line %d, column %d: %s", e.Line, e.Col, e.Msg)
}

// Is reports ErrSyntax.
func (e *SyntaxError) Is(target error) bool { return target == ErrSyntax }

// ValueError reports a variable whose value cannot be read as asked.
type ValueError struct {
	Name, Value, Want string // Want is "bool", "int" or "int32"
	Line              int
	Range             bool // the number is well formed but out of range
}

func (e *ValueError) Error() string {
	what := "bad"
	if e.Range {
		what = "out of range"
	}
	return fmt.Sprintf("gitconfig: %s %s value %q for %s (line %d)", what, e.Want, e.Value, e.Name, e.Line)
}

// Is reports ErrValue.
func (e *ValueError) Is(target error) bool { return target == ErrValue }

// Entry is one variable. Section and Key are lower-cased (they are
// case-insensitive); Subsection is exactly as written, except that the
// deprecated [section.subsection] form lower-cases it, as git does.
type Entry struct {
	Section       string
	Subsection    string
	HasSubsection bool // [a ""] has an empty subsection, [a] none
	Key           string
	Value         string
	HasValue      bool // false for a bare `name`, which means true
	Line          int
}

// Name is the canonical dotted name, as `git config --list` prints it.
func (e Entry) Name() string {
	if e.Section == "" && !e.HasSubsection {
		return e.Key
	}
	if e.HasSubsection {
		return e.Section + "." + e.Subsection + "." + e.Key
	}
	return e.Section + "." + e.Key
}

// Include is an include directive that was detected and not followed:
// `include.path` or `includeIf.<condition>.path`.
type Include struct {
	Line        int
	Name        string // canonical name of the variable
	Value       string
	Condition   string // the includeIf condition, "" for include.path
	Conditional bool
}

// Config is a parsed file. It is immutable after Parse.
type Config struct {
	Entries  []Entry
	Includes []Include
}

// Parse reads at most lim.MaxBytes from r (ErrTooLarge above) and parses it.
func Parse(r io.Reader, lim Limits) (*Config, error) {
	if lim.MaxBytes <= 0 {
		lim.MaxBytes = DefaultMaxBytes
	}
	if lim.MaxEntries <= 0 {
		lim.MaxEntries = DefaultMaxEntries
	}
	b, err := io.ReadAll(io.LimitReader(r, lim.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	return ParseBytes(b, lim) // refuses b longer than MaxBytes
}

// ParseBytes parses b, which the caller has already bounded; the entry limit
// and the syntax are still enforced, and so is MaxBytes.
func ParseBytes(b []byte, lim Limits) (*Config, error) {
	if lim.MaxBytes <= 0 {
		lim.MaxBytes = DefaultMaxBytes
	}
	if lim.MaxEntries <= 0 {
		lim.MaxEntries = DefaultMaxEntries
	}
	if int64(len(b)) > lim.MaxBytes {
		return nil, fmt.Errorf("%w: input is larger than %d bytes", ErrTooLarge, lim.MaxBytes)
	}
	p := &parser{b: b, line: 1, max: lim.MaxEntries}
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		p.i, p.ls = 3, 3
	}
	if err := p.parse(); err != nil {
		return nil, err
	}
	return &p.cfg, nil
}

type parser struct {
	b    []byte
	i    int // next byte
	ls   int // index of the start of the current line
	line int
	// position of the last byte returned by next, for errors
	cl, cc int

	max int
	cfg Config

	haveSection bool
	section     string
	sub         string
	hasSub      bool
}

const eof = -1

// next returns the next byte, folding CRLF to LF, or eof.
func (p *parser) next() int {
	p.cl, p.cc = p.line, p.i-p.ls+1
	if p.i >= len(p.b) {
		return eof
	}
	c := p.b[p.i]
	p.i++
	if c == '\r' && p.i < len(p.b) && p.b[p.i] == '\n' {
		p.i++
		c = '\n'
	}
	if c == '\n' {
		p.line++
		p.ls = p.i
	}
	return int(c)
}

func (p *parser) errf(format string, a ...any) error {
	return &SyntaxError{Line: p.cl, Col: p.cc, Msg: fmt.Sprintf(format, a...)}
}

func isSpace(c int) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
func isAlpha(c int) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isAlnum(c int) bool { return isAlpha(c) || c >= '0' && c <= '9' }

func lower(c int) byte {
	if c >= 'A' && c <= 'Z' {
		return byte(c + 'a' - 'A')
	}
	return byte(c)
}

func (p *parser) parse() error {
	for {
		c := p.next()
		switch {
		case c == eof:
			return nil
		case c == 0:
			return p.errf("NUL byte")
		case isSpace(c):
		case c == '#' || c == ';':
			if err := p.skipComment(); err != nil {
				return err
			}
		case c == '[':
			if err := p.section_(); err != nil {
				return err
			}
		case isAlpha(c):
			// git's parser accepts a variable before any header (its lookup
			// then rejects the name); the entry has an empty Section and no
			// Lookup name can match it.
			if err := p.variable(byte(c)); err != nil {
				return err
			}
		default:
			return p.errf("unexpected character %q", rune(c))
		}
	}
}

// skipComment consumes to the end of the line (a comment is not continued).
func (p *parser) skipComment() error {
	for {
		c := p.next()
		switch c {
		case eof, '\n':
			return nil
		case 0:
			return p.errf("NUL byte")
		}
	}
}

// section_ parses a header after '['.
func (p *parser) section_() error {
	var name []byte
	for {
		c := p.next()
		switch {
		case c == ']':
			if len(name) == 0 {
				return p.errf("empty section name")
			}
			return p.setSection(string(name), "", false)
		case c == ' ' || c == '\t':
			return p.extendedSection(string(name))
		case isAlnum(c) || c == '-' || c == '.':
			name = append(name, lower(c))
		case c == eof || c == '\n':
			return p.errf("unterminated section header")
		default:
			return p.errf("invalid character %q in section name", rune(c))
		}
	}
}

func (p *parser) extendedSection(name string) error {
	if strings.IndexByte(name, '.') >= 0 {
		return p.errf("section %q cannot have both a dot and a quoted subsection", name)
	}
	c := p.next()
	for c == ' ' || c == '\t' {
		c = p.next()
	}
	if c != '"' {
		return p.errf("expected a quoted subsection")
	}
	var sub []byte
	for {
		c = p.next()
		switch c {
		case '"':
			if c = p.next(); c != ']' {
				return p.errf("expected ']' after the subsection")
			}
			return p.setSection(name, string(sub), true)
		case '\\':
			c = p.next()
			if c == eof || c == '\n' {
				return p.errf("unterminated subsection")
			}
			if c == 0 {
				return p.errf("NUL byte")
			}
			sub = append(sub, byte(c))
		case eof, '\n':
			return p.errf("unterminated subsection")
		case 0:
			return p.errf("NUL byte")
		default:
			sub = append(sub, byte(c))
		}
	}
}

// setSection records a header. A dotted name is the deprecated
// [section.subsection] form: split at the first dot, already lower-cased.
func (p *parser) setSection(name, sub string, hasSub bool) error {
	if !hasSub {
		if i := strings.IndexByte(name, '.'); i >= 0 {
			name, sub, hasSub = name[:i], name[i+1:], true
		}
	}
	p.haveSection, p.section, p.sub, p.hasSub = true, name, sub, hasSub
	return nil
}

// variable parses `name`, `name = value` after the first letter of name.
func (p *parser) variable(first byte) error {
	line := p.cl
	key := []byte{lower(int(first))}
	c := p.next()
	for isAlnum(c) || c == '-' {
		key = append(key, lower(c))
		c = p.next()
	}
	for c == ' ' || c == '\t' {
		c = p.next()
	}
	e := Entry{Section: p.section, Subsection: p.sub, HasSubsection: p.hasSub, Key: string(key), Line: line}
	switch {
	case c == '\n' || c == eof:
	case c == '=':
		v, err := p.value()
		if err != nil {
			return err
		}
		e.Value, e.HasValue = v, true
	case c == 0:
		return p.errf("NUL byte")
	default:
		return p.errf("unexpected character %q after the variable name", rune(c))
	}
	if len(p.cfg.Entries) >= p.max {
		return fmt.Errorf("%w: more than %d variables", ErrTooLarge, p.max)
	}
	p.cfg.Entries = append(p.cfg.Entries, e)
	p.noteInclude(e)
	return nil
}

// value parses a value after '=' up to the end of the line.
func (p *parser) value() (string, error) {
	var v []byte
	quoted, comment := false, false
	var space []byte // unquoted whitespace seen since the last kept byte
	for {
		c := p.next()
		switch {
		case c == eof || c == '\n':
			if quoted {
				return "", p.errf("unterminated quoted value")
			}
			return string(v), nil
		case c == 0:
			return "", p.errf("NUL byte")
		case comment:
		case (c == ' ' || c == '\t' || c == '\r') && !quoted:
			space = append(space, byte(c))
		case c == '"':
			p.flush(&v, &space)
			quoted = !quoted
		case !quoted && (c == '#' || c == ';'):
			comment = true
		case c == '\\':
			c = p.next()
			var r byte
			switch c {
			case '\n':
				// Continuation: the backslash and the line end vanish.
				// The whitespace seen before them is kept as it is.
				continue
			case 'n':
				r = '\n'
			case 't':
				r = '\t'
			case 'b':
				r = '\b'
			case '"', '\\':
				r = byte(c)
			case eof:
				// git accepts a lone backslash at the very end of the file.
				if quoted {
					return "", p.errf("unterminated quoted value")
				}
				return string(v), nil
			default:
				return "", p.errf("invalid escape sequence \\%c", rune(c))
			}
			p.flush(&v, &space)
			v = append(v, r)
		default:
			p.flush(&v, &space)
			v = append(v, byte(c))
		}
	}
}

// flush appends pending unquoted whitespace, but never at the start of the
// value (leading whitespace is discarded; trailing is never flushed).
func (p *parser) flush(v *[]byte, space *[]byte) {
	if len(*v) > 0 {
		*v = append(*v, *space...)
	}
	*space = (*space)[:0]
}

func (p *parser) noteInclude(e Entry) {
	switch {
	case e.Section == "include" && !e.HasSubsection && e.Key == "path":
		p.cfg.Includes = append(p.cfg.Includes, Include{Line: e.Line, Name: e.Name(), Value: e.Value})
	case e.Section == "includeif" && e.HasSubsection && e.Key == "path":
		p.cfg.Includes = append(p.cfg.Includes, Include{Line: e.Line, Name: e.Name(), Value: e.Value, Condition: e.Subsection, Conditional: true})
	}
}
