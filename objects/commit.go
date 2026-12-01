package objects

import (
	"bytes"
	"strconv"
	"strings"
)

// Signature is an author, committer or tagger line: "Name <email> time zone".
type Signature struct {
	Name  string
	Email string
	// When is the Unix time in seconds, as written.
	When int64
	// TZ is the zone exactly as written: five bytes, a sign and four digits
	// ("+0000", "-0130", "+0530"; git does not check the minutes are below 60,
	// and neither does this).
	TZ string
}

// OffsetSeconds returns TZ as seconds east of UTC, "-0130" being -5400.
func (s Signature) OffsetSeconds() int {
	if len(s.TZ) != 5 {
		return 0
	}
	n := int(s.TZ[1]-'0')*1000 + int(s.TZ[2]-'0')*100 + int(s.TZ[3]-'0')*10 + int(s.TZ[4]-'0')
	h, m := n/100, n%100
	sec := h*3600 + m*60
	if s.TZ[0] == '-' {
		return -sec
	}
	return sec
}

// String renders the line as git writes it (without a trailing LF).
func (s Signature) String() string {
	return s.Name + " <" + s.Email + "> " + strconv.FormatInt(s.When, 10) + " " + s.TZ
}

// hasControl reports a byte below 0x20 (LF, CR, NUL, ESC, tab...) or 0x7f, the
// rule checkTagName applies to a tag name.
func hasControl(b []byte) bool {
	for _, c := range b {
		if c < 32 || c == 127 {
			return true
		}
	}
	return false
}

// check refuses a Signature that String would write as something parseSignature
// reads back differently or refuses: '<' or '>' in the name or email (they would
// end the field), a control byte there (LF would end the line, NUL is refused by
// git's fsck), a negative time, a zone that is not a sign and four digits.
func (s Signature) check() error {
	if strings.ContainsAny(s.Name, "<>") || hasControl([]byte(s.Name)) {
		return corrupt("identity: '<', '>' or a control byte in the name")
	}
	if strings.ContainsAny(s.Email, "<>") || hasControl([]byte(s.Email)) {
		return corrupt("identity: '<', '>' or a control byte in the email")
	}
	if s.When < 0 {
		return corrupt("identity: negative time")
	}
	z := s.TZ
	if len(z) != 5 || (z[0] != '+' && z[0] != '-') {
		return corrupt("identity: malformed time zone")
	}
	for _, c := range []byte(z[1:]) {
		if c < '0' || c > '9' {
			return corrupt("identity: malformed time zone")
		}
	}
	return nil
}

// parseSignature decodes "Name <email> time zone". The name is the text before
// " <" (possibly empty); the email holds neither '<' nor '>'.
func parseSignature(b []byte) (Signature, error) {
	var s Signature
	lt := bytes.IndexByte(b, '<')
	if lt < 0 {
		return s, corrupt("identity without '<'")
	}
	// "<a@b> 1 +0000" (no name, no space) is read by git but would be written
	// back as " <a@b> ...": it is another byte string, so it is refused.
	if lt == 0 || b[lt-1] != ' ' {
		return s, noncanon("identity: no space before '<'")
	}
	name := b[:lt-1]
	if bytes.IndexByte(name, '>') >= 0 {
		return s, corrupt("identity: '>' in the name")
	}
	if hasControl(name) {
		return s, corrupt("identity: control byte in the name")
	}
	gt := bytes.IndexByte(b[lt:], '>')
	if gt < 0 {
		return s, corrupt("identity without '>'")
	}
	gt += lt
	email := b[lt+1 : gt]
	if bytes.IndexByte(email, '<') >= 0 {
		return s, corrupt("identity: '<' in the email")
	}
	if hasControl(email) {
		return s, corrupt("identity: control byte in the email")
	}
	rest, ok := bytes.CutPrefix(b[gt+1:], []byte(" "))
	if !ok {
		return s, corrupt("identity: no date")
	}
	// No space after the date leaves no zone, which the check below refuses; an
	// empty or oversized date is refused by ParseInt.
	date, zone, _ := bytes.Cut(rest, []byte(" "))
	for _, c := range date {
		if c < '0' || c > '9' {
			return s, corrupt("identity: malformed date")
		}
	}
	if len(date) > 1 && date[0] == '0' {
		return s, noncanon("identity: zero-padded date")
	}
	when, err := strconv.ParseInt(string(date), 10, 64)
	if err != nil {
		return s, corrupt("identity: date out of range")
	}
	if len(zone) != 5 || (zone[0] != '+' && zone[0] != '-') {
		return s, corrupt("identity: malformed time zone")
	}
	for _, c := range zone[1:] {
		if c < '0' || c > '9' {
			return s, corrupt("identity: malformed time zone")
		}
	}
	return Signature{Name: string(name), Email: string(email), When: when, TZ: string(zone)}, nil
}

// Header is an extra header of a commit (gpgsig, mergetag, encoding, ...).
// Value holds the lines of a multi-line header joined with LF, the single
// space that starts each continuation line removed, so a gpgsig Value is the
// armored signature as signed; Encode puts the spaces back.
type Header struct {
	Key   string
	Value string
}

// CommitObject is a decoded commit.
type CommitObject struct {
	Tree      ID
	Parents   []ID
	Author    Signature
	Committer Signature
	// Headers are the headers after "committer", in order, verbatim.
	Headers []Header
	// Message is everything after the blank line that ends the headers; the
	// blank line is required (an object without it is refused as non-canonical).
	Message string
}

// Header returns the value of the first extra header named key.
func (c *CommitObject) Header(key string) (string, bool) {
	for _, h := range c.Headers {
		if h.Key == key {
			return h.Value, true
		}
	}
	return "", false
}

// GPGSig returns the "gpgsig" header (a PGP or SSH signature), or "".
func (c *CommitObject) GPGSig() string { v, _ := c.Header("gpgsig"); return v }

// Encode returns the object content as git writes it. It refuses what
// DecodeCommit would not read back as the same value: an identity with '<', '>'
// or a control byte in a name or email, a bad time or zone, a header key that is
// empty or holds a space or LF, a NUL in a header, a second gpgsig or
// gpgsig-sha256 header, more parents or headers than the bounds, an object over
// MaxObjectBytes.
func (c *CommitObject) Encode() ([]byte, error) {
	if len(c.Parents) > maxTreeEntries {
		return nil, limit("commit: more than %d parents", maxTreeEntries)
	}
	if len(c.Headers) > maxHeaders {
		return nil, limit("more than %d headers", maxHeaders)
	}
	if err := c.Author.check(); err != nil {
		return nil, err
	}
	if err := c.Committer.check(); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("tree " + c.Tree.String() + "\n")
	for _, p := range c.Parents {
		b.WriteString("parent " + p.String() + "\n")
	}
	b.WriteString("author " + c.Author.String() + "\n")
	b.WriteString("committer " + c.Committer.String() + "\n")
	var sigs sigSeen
	for _, h := range c.Headers {
		if h.Key == "" || strings.ContainsAny(h.Key, " \n") {
			return nil, corrupt("header key %q is empty or holds a space or LF", h.Key)
		}
		if strings.IndexByte(h.Key, 0) >= 0 || strings.IndexByte(h.Value, 0) >= 0 {
			return nil, corrupt("NUL in the header %q", h.Key)
		}
		if err := sigs.add(h.Key); err != nil {
			return nil, err
		}
		b.WriteString(h.Key + " " + strings.ReplaceAll(h.Value, "\n", "\n ") + "\n")
	}
	b.WriteString("\n" + c.Message)
	if err := checkSize(b.Len()); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// DecodeCommit decodes the inflated content of a commit object. The headers
// must come in git's order: tree, parent*, author, committer, then any others
// (gitformat-signature(5): the gpgsig header sits between the committer line
// and the blank line).
func DecodeCommit(data []byte) (*CommitObject, error) {
	if err := checkSize(len(data)); err != nil {
		return nil, err
	}
	var c CommitObject
	// A line missing its final LF is read as a line: what is wrong with the
	// object is then found where it is, not reported as a missing LF.
	line, b := nextLine(data)
	v, has := bytes.CutPrefix(line, []byte("tree "))
	if !has {
		return nil, corrupt("commit: first line is not a tree line")
	}
	var ok bool
	if c.Tree, ok = parseObjectID(v); !ok {
		return nil, corrupt("commit: malformed tree id")
	}
	for {
		line, rest := nextLine(b)
		v, has := bytes.CutPrefix(line, []byte("parent "))
		if !has {
			break
		}
		id, ok := parseObjectID(v)
		if !ok {
			return nil, corrupt("commit: malformed parent id")
		}
		if len(c.Parents) >= maxTreeEntries {
			return nil, limit("commit: more than %d parents", maxTreeEntries)
		}
		c.Parents = append(c.Parents, id)
		b = rest
	}
	var err error
	line, b = nextLine(b)
	if v, has = bytes.CutPrefix(line, []byte("author ")); !has {
		return nil, corrupt("commit: missing author line")
	}
	if c.Author, err = parseSignature(v); err != nil {
		return nil, err
	}
	line, b = nextLine(b)
	if v, has = bytes.CutPrefix(line, []byte("committer ")); !has {
		return nil, corrupt("commit: missing committer line")
	}
	if c.Committer, err = parseSignature(v); err != nil {
		return nil, err
	}
	c.Headers, c.Message, err = decodeHeaders(b, maxHeaders)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// sigSeen refuses a second gpgsig or gpgsig-sha256 header: git verifies the
// concatenation of them all, GPGSig would return one, and a reader that took
// the first would check a different signature than a reader that took the last.
type sigSeen struct{ sig, sig256 bool }

func (s *sigSeen) add(key string) error {
	var seen *bool
	switch key {
	case "gpgsig":
		seen = &s.sig
	case "gpgsig-sha256":
		seen = &s.sig256
	default:
		return nil
	}
	if *seen {
		return corrupt("commit: more than one %s header", key)
	}
	*seen = true
	return nil
}

// decodeHeaders reads "key value" headers (continuation lines start with a
// space) up to the blank line, and returns the rest as the message. A NUL in a
// header, as in git's fsck, is refused.
func decodeHeaders(b []byte, max int) ([]Header, string, error) {
	var hs []Header
	var sigs sigSeen
	for len(b) > 0 {
		// A last line with no LF is refused below: as a continuation, as a header
		// with no space, or by the missing blank line once the loop ends.
		line, rest, _ := cutLine(b)
		if len(line) == 0 {
			return hs, string(rest), nil
		}
		if line[0] == ' ' {
			return nil, "", corrupt("continuation line without a header")
		}
		if len(hs) >= max {
			return nil, "", limit("more than %d headers", max)
		}
		key, val, found := bytes.Cut(line, []byte(" "))
		if !found { // "k" and "k " would both read as key k, empty value
			return nil, "", noncanon("header %q without a space", clip(key))
		}
		if err := sigs.add(string(key)); err != nil {
			return nil, "", err
		}
		var sb strings.Builder
		sb.Write(val)
		b = rest
		for len(b) > 0 && b[0] == ' ' {
			l, r, _ := cutLine(b)
			sb.WriteByte('\n')
			sb.Write(l[1:])
			b = r
		}
		if bytes.IndexByte(key, 0) >= 0 || strings.IndexByte(sb.String(), 0) >= 0 {
			return nil, "", corrupt("NUL in the header %q", clip(key))
		}
		hs = append(hs, Header{Key: string(key), Value: sb.String()})
	}
	return nil, "", noncanon("no blank line after the headers")
}

// nextLine returns the first line without its LF and the rest; a last line with
// no LF is returned whole.
func nextLine(b []byte) (line, rest []byte) {
	line, rest, _ = cutLine(b)
	return line, rest
}

// cutLine is nextLine that also reports whether the line ended in an LF.
func cutLine(b []byte) (line, rest []byte, ok bool) {
	i := bytes.IndexByte(b, '\n')
	if i < 0 {
		return b, nil, false
	}
	return b[:i], b[i+1:], true
}
