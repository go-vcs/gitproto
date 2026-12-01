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

// Encode returns the object content as git writes it.
func (t *TagObject) Encode() []byte {
	var b strings.Builder
	b.WriteString("object " + t.Target.String() + "\ntype " + t.TargetType.String() + "\ntag " + t.Name + "\n")
	if t.Tagger != nil {
		b.WriteString("tagger " + t.Tagger.String() + "\n")
	}
	b.WriteString("\n" + t.Message + t.Signature)
	return []byte(b.String())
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
	// Without the "type " prefix the line is not a type name either.
	v, _ = bytes.CutPrefix(line, []byte("type "))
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
	if v, has = bytes.CutPrefix(line, []byte("tag ")); !has || len(v) == 0 {
		return nil, corrupt("tag: missing tag line")
	}
	for _, c := range v {
		if c < 32 || c == 127 {
			return nil, corrupt("tag: control byte in the tag name")
		}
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
	// Whatever follows is the blank line and the message; a tag object with
	// neither is accepted.
	if len(b) > 0 {
		line, rest := nextLine(b)
		if len(line) != 0 {
			return nil, corrupt("tag: unexpected header after the tagger")
		}
		b = rest
	}
	msg, sig := splitSignature(string(b))
	t.Message, t.Signature = msg, sig
	return &t, nil
}

// splitSignature cuts s at the first line that begins a signature.
func splitSignature(s string) (msg, sig string) {
	for i := 0; i < len(s); {
		line := s[i:]
		for _, m := range signatureMarkers {
			if strings.HasPrefix(line, m) {
				return s[:i], s[i:]
			}
		}
		j := strings.IndexByte(line, '\n')
		if j < 0 {
			break
		}
		i += j + 1
	}
	return s, ""
}
