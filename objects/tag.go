package objects

import (
	"bytes"
	"strings"
)

// signatureMarkers begin the signature a tag carries after its message
// (gitformat-signature(5): PGP, PGP in RFC 1991 form, SSH, X.509).
var signatureMarkers = []string{
	"-----BEGIN PGP SIGNATURE-----",
	"-----BEGIN PGP MESSAGE-----",
	"-----BEGIN SSH SIGNATURE-----",
	"-----BEGIN SIGNED MESSAGE-----",
}

// TagObject is a decoded annotated tag.
type TagObject struct {
	// Target is the tagged object and TargetType its type.
	Target     ID
	TargetType Type
	// Name is the tag's name.
	Name string
	// Tagger is nil for the old tags that have no tagger line.
	Tagger *Signature
	// Message is the text after the blank line, without the signature.
	Message string
	// Signature is the armored signature appended to the message, from its
	// BEGIN line to the end of the object, or "".
	Signature string
}

// Encode returns the object content as git writes it. It refuses what
// DecodeTag would not read back as the same value: a TargetType that is not one
// of the four, an empty name or one holding a control byte, a bad tagger, a
// Message and Signature that do not split back at the same place (a Signature
// that does not begin at a marker line, or a marker line inside the Message
// after which a Signature follows), an object over MaxObjectBytes.
func (t *TagObject) Encode() ([]byte, error) {
	switch t.TargetType {
	case Commit, Tree, Blob, Tag:
	default:
		return nil, corrupt("tag: unknown target type %d", uint8(t.TargetType))
	}
	if err := checkTagName([]byte(t.Name)); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("object " + t.Target.String() + "\ntype " + t.TargetType.String() + "\ntag " + t.Name + "\n")
	if t.Tagger != nil {
		if err := t.Tagger.check(); err != nil {
			return nil, err
		}
		b.WriteString("tagger " + t.Tagger.String() + "\n")
	}
	if msg, sig := splitSignature(t.Message + t.Signature); msg != t.Message || sig != t.Signature {
		return nil, corrupt("tag: the message and the signature do not split back where they were")
	}
	b.WriteString("\n" + t.Message + t.Signature)
	if err := checkSize(b.Len()); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func checkTagName(v []byte) error {
	if len(v) == 0 {
		return corrupt("tag: empty tag name")
	}
	for _, c := range v {
		if c < 32 || c == 127 {
			return corrupt("tag: control byte in the tag name")
		}
	}
	return nil
}

// DecodeTag decodes the inflated content of an annotated tag.
func DecodeTag(data []byte) (*TagObject, error) {
	if err := checkSize(len(data)); err != nil {
		return nil, err
	}
	var t TagObject
	// A line missing its final LF is read as a line (see DecodeCommit).
	line, b := nextLine(data)
	v, has := bytes.CutPrefix(line, []byte("object "))
	if !has {
		return nil, corrupt("tag: first line is not an object line")
	}
	var ok bool
	if t.Target, ok = parseObjectID(v); !ok {
		return nil, corrupt("tag: malformed object id")
	}
	line, b = nextLine(b)
	v, has = bytes.CutPrefix(line, []byte("type "))
	if !has {
		return nil, corrupt("tag: second line is not a type line")
	}
	switch string(v) {
	case "commit":
		t.TargetType = Commit
	case "tree":
		t.TargetType = Tree
	case "blob":
		t.TargetType = Blob
	case "tag":
		t.TargetType = Tag
	default:
		return nil, corrupt("tag: unknown target type")
	}
	line, b = nextLine(b)
	if v, has = bytes.CutPrefix(line, []byte("tag ")); !has {
		return nil, corrupt("tag: missing tag line")
	}
	if err := checkTagName(v); err != nil {
		return nil, err
	}
	t.Name = string(v)
	line, rest := nextLine(b)
	if v, has = bytes.CutPrefix(line, []byte("tagger ")); has {
		s, err := parseSignature(v)
		if err != nil {
			return nil, err
		}
		t.Tagger = &s
		b = rest
	}
	// The blank line is required: without it Encode would add one, and the two
	// objects would read the same.
	if len(b) == 0 {
		return nil, noncanon("tag: no blank line after the headers")
	}
	if b[0] != '\n' {
		return nil, corrupt("tag: unexpected header after the tagger")
	}
	msg, sig := splitSignature(string(b[1:]))
	t.Message, t.Signature = msg, sig
	return &t, nil
}

// splitSignature cuts s at the LAST line that begins a signature, as git's
// parse_signed_buffer (gpg-interface.c) does: it keeps the match of the last
// such line, so an earlier marker line stays in the message.
func splitSignature(s string) (msg, sig string) {
	cut := len(s)
	for i := 0; i < len(s); {
		line := s[i:]
		for _, m := range signatureMarkers {
			if strings.HasPrefix(line, m) {
				cut = i
				break
			}
		}
		j := strings.IndexByte(line, '\n')
		if j < 0 {
			break
		}
		i += j + 1
	}
	return s[:cut], s[cut:]
}
