// Package receivepack parses the client side of git-receive-pack and writes
// its reply, as specified by gitprotocol-pack(5) ("Reference Update Request
// and Packfile Transfer", "Report Status") and gitprotocol-capabilities(5).
//
// Parse reads everything that precedes the packfile and returns a plain
// Request value, so that a forge can run its push policy (who may update which
// ref, ref names, number of commands, whether a pack is expected at all)
// BEFORE a single byte of pack is read. It never reads the pack: after a
// successful Parse the pktline.Reader's source is positioned on the first
// byte of the pack (pktline.Reader does no read-ahead).
package receivepack

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-vcs/gitproto/pktline"
)

// ZeroID is the all-zero object id: "no object" in a command.
const ZeroID = "0000000000000000000000000000000000000000"

// Limits bound what one command list may cost. A zero field means the
// default; a negative one is refused by Validate.
type Limits struct {
	// MaxCommands bounds the reference update commands.
	MaxCommands int
	// MaxRefNameBytes bounds one ref name.
	MaxRefNameBytes int
	// MaxPushOptions bounds the push-option lines.
	MaxPushOptions int
	// MaxPushOptionBytes bounds one push-option line.
	MaxPushOptionBytes int
	// MaxRequestBytes bounds the bytes read before the pack.
	MaxRequestBytes int64
}

// DefaultLimits are used for every zero field of Limits.
var DefaultLimits = Limits{
	MaxCommands:        10_000,
	MaxRefNameBytes:    1024,
	MaxPushOptions:     256,
	MaxPushOptionBytes: 4096,
	MaxRequestBytes:    8 << 20,
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits
	if l.MaxCommands == 0 {
		l.MaxCommands = d.MaxCommands
	}
	if l.MaxRefNameBytes == 0 {
		l.MaxRefNameBytes = d.MaxRefNameBytes
	}
	if l.MaxPushOptions == 0 {
		l.MaxPushOptions = d.MaxPushOptions
	}
	if l.MaxPushOptionBytes == 0 {
		l.MaxPushOptionBytes = d.MaxPushOptionBytes
	}
	if l.MaxRequestBytes == 0 {
		l.MaxRequestBytes = d.MaxRequestBytes
	}
	return l
}

// Validate refuses negative limits.
func (l Limits) Validate() error {
	if l.MaxCommands < 0 || l.MaxRefNameBytes < 0 || l.MaxPushOptions < 0 || l.MaxPushOptionBytes < 0 || l.MaxRequestBytes < 0 {
		return errors.New("receivepack: negative limit")
	}
	return nil
}

// ProtocolError is a refusal caused by the client's request.
type ProtocolError struct{ Msg string }

func (e *ProtocolError) Error() string { return "receivepack: " + e.Msg }

func protoErr(format string, a ...any) error {
	return &ProtocolError{Msg: fmt.Sprintf(format, a...)}
}

// Command is one reference update command.
type Command struct {
	// Old is the id the client believes the ref has; ZeroID creates the ref.
	Old string
	// New is the id to set; ZeroID deletes the ref.
	New string
	// Ref is the full ref name, validated like git check-ref-format.
	Ref string
}

// Create reports whether the command creates the ref.
func (c Command) Create() bool { return c.Old == ZeroID }

// Delete reports whether the command deletes the ref.
func (c Command) Delete() bool { return c.New == ZeroID }

// Capabilities is the capability list the client sent with its first command.
type Capabilities struct {
	ReportStatus   bool
	ReportStatusV2 bool
	Atomic         bool
	OfsDelta       bool
	// SideBand64k is set when the client asked for side-band-64k.
	SideBand64k bool
	Quiet       bool
	PushOptions bool
	// Agent is the client's agent string, or "".
	Agent string
}

// Request is a parsed receive-pack command list.
type Request struct {
	Commands []Command
	Caps     Capabilities
	// PushOptions are the push-option lines, in order (LF stripped).
	PushOptions []string
	// WantsPack is true when the client sends a packfile: at least one
	// command is not a delete (gitprotocol-pack: "the packfile MUST NOT be
	// sent if the only commands used are delete").
	WantsPack bool
}

// Parse reads one receive-pack command list from r.
//
// It returns io.EOF when the stream ends before any packet or on a lone
// flush-pkt (a client that found nothing to push; git sends exactly that). A
// "shallow" line, a push certificate, an unknown capability, an unsupported
// object format, duplicate or malformed commands, or two commands whose refs
// conflict as a file and a directory ("refs/heads/a" and "refs/heads/a/b"), are
// *ProtocolError. Invalid limits (Limits.Validate) are refused first, with an
// ordinary error. Refs that differ only by case or Unicode normalisation are
// distinct here: Request.FoldCollision finds them, for a forge whose storage
// folds names.
// Transport failures are returned as read.
func Parse(r *pktline.Reader, lim Limits) (*Request, error) {
	if err := lim.Validate(); err != nil {
		return nil, err
	}
	lim = lim.withDefaults()
	start := r.Consumed()
	read := func() (pktline.Packet, error) {
		p, err := r.Read()
		if err != nil {
			switch {
			case errors.Is(err, pktline.ErrBadLength), errors.Is(err, pktline.ErrReserved), errors.Is(err, pktline.ErrTooLong):
				return p, protoErr("malformed pkt-line: %v", err)
			case errors.Is(err, io.ErrUnexpectedEOF):
				return p, protoErr("request truncated")
			}
			return p, err
		}
		if r.Consumed()-start > lim.MaxRequestBytes {
			return p, protoErr("request exceeds %d bytes", lim.MaxRequestBytes)
		}
		return p, nil
	}
	truncated := func(err error) error {
		if err == io.EOF {
			return protoErr("request truncated")
		}
		return err
	}

	req := &Request{}
	seen := map[string]bool{}
	dirs := map[string]bool{} // every proper prefix, up to a "/", of a ref in seen
	first := true
	for {
		p, err := read()
		if err != nil {
			if first {
				return nil, err // io.EOF here is a clean end
			}
			return nil, truncated(err)
		}
		switch p.Kind {
		case pktline.Flush:
			if first {
				return nil, io.EOF
			}
			goto commandsDone
		case pktline.Data:
		default:
			return nil, protoErr("unexpected %s packet in command list", p.Kind)
		}
		line := pktline.Text(p.Data)
		if first {
			if strings.HasPrefix(string(line), "shallow ") {
				return nil, protoErr("shallow pushes are not supported")
			}
			if strings.HasPrefix(string(line), "push-cert") {
				return nil, protoErr("signed pushes (push-cert) are not supported")
			}
		}
		cmdText := line
		if first {
			var caps []byte
			var found bool
			cmdText, caps, found = cutNUL(line)
			if !found {
				return nil, protoErr("first command carries no capability list")
			}
			if err := parseCaps(string(caps), &req.Caps); err != nil {
				return nil, err
			}
		}
		// A NUL in a later command ends up in the ref name, which
		// CheckRefName refuses as a control byte.
		first = false
		if len(req.Commands) >= lim.MaxCommands {
			return nil, protoErr("more than %d commands", lim.MaxCommands)
		}
		cmd, err := parseCommand(string(cmdText), lim)
		if err != nil {
			return nil, err
		}
		if seen[cmd.Ref] {
			return nil, protoErr("duplicate command for %q", clip(cmd.Ref))
		}
		seen[cmd.Ref] = true
		if dirs[cmd.Ref] {
			return nil, protoErr("%q is a directory of another command's ref", clip(cmd.Ref))
		}
		for i := 0; i < len(cmd.Ref); i++ {
			if cmd.Ref[i] == '/' {
				if seen[cmd.Ref[:i]] {
					return nil, protoErr("%q is below another command's ref", clip(cmd.Ref))
				}
				dirs[cmd.Ref[:i]] = true
			}
		}
		req.Commands = append(req.Commands, cmd)
		if !cmd.Delete() {
			req.WantsPack = true
		}
	}
commandsDone:
	if req.Caps.ReportStatus && req.Caps.ReportStatusV2 {
		// git accepts both and prefers v2; we do too.
		req.Caps.ReportStatus = false
	}
	if req.Caps.PushOptions {
		for {
			p, err := read()
			if err != nil {
				return nil, truncated(err)
			}
			if p.Kind == pktline.Flush {
				break
			}
			if p.Kind != pktline.Data {
				return nil, protoErr("unexpected %s packet in push options", p.Kind)
			}
			if len(req.PushOptions) >= lim.MaxPushOptions {
				return nil, protoErr("more than %d push options", lim.MaxPushOptions)
			}
			opt := pktline.Text(p.Data)
			if len(opt) > lim.MaxPushOptionBytes {
				return nil, protoErr("push option longer than %d bytes", lim.MaxPushOptionBytes)
			}
			for _, c := range opt {
				if c == 0 {
					return nil, protoErr("NUL byte in a push option")
				}
			}
			req.PushOptions = append(req.PushOptions, string(opt))
		}
	}
	return req, nil
}

func cutNUL(b []byte) (before, after []byte, found bool) {
	for i, c := range b {
		if c == 0 {
			return b[:i], b[i+1:], true
		}
	}
	return b, nil, false
}

func parseCaps(s string, c *Capabilities) error {
	seen := map[string]bool{}
	for _, tok := range strings.Split(s, " ") {
		if tok == "" {
			// A leading space is tolerated by git ("\0 report-status"); an
			// empty token elsewhere is a malformed list.
			continue
		}
		key, value, hasValue := strings.Cut(tok, "=")
		if seen[key] {
			return protoErr("duplicate capability %q", clip(key))
		}
		seen[key] = true
		switch key {
		case "report-status":
			c.ReportStatus = true
		case "report-status-v2":
			c.ReportStatusV2 = true
		case "atomic":
			c.Atomic = true
		case "ofs-delta":
			c.OfsDelta = true
		case "side-band-64k":
			c.SideBand64k = true
		case "side-band":
			return protoErr("capability side-band is not supported, use side-band-64k")
		case "quiet":
			c.Quiet = true
		case "push-options":
			c.PushOptions = true
		case "delete-refs":
			// Advertised by servers; tolerated if echoed.
		case "object-format":
			if value != "sha1" {
				return protoErr("unsupported object-format %q (only sha1)", clip(value))
			}
		case "agent":
			if !hasValue || value == "" {
				return protoErr("empty agent")
			}
			for i := 0; i < len(value); i++ {
				if value[i] <= 32 || value[i] >= 127 {
					return protoErr("agent contains a non-printable byte")
				}
			}
			c.Agent = value
		default:
			return protoErr("unsupported capability %q", clip(key))
		}
		if hasValue && key != "agent" && key != "object-format" {
			return protoErr("capability %q takes no value", clip(key))
		}
	}
	return nil
}

func parseCommand(s string, lim Limits) (Command, error) {
	// <old> SP <new> SP <ref>
	if len(s) < 83 || s[40] != ' ' || s[81] != ' ' {
		return Command{}, protoErr("malformed command")
	}
	c := Command{Old: s[:40], New: s[41:81], Ref: s[82:]}
	if !validID(c.Old) || !validID(c.New) {
		return Command{}, protoErr("malformed object id in command")
	}
	if c.Old == ZeroID && c.New == ZeroID {
		return Command{}, protoErr("command creates and deletes %q", clip(c.Ref))
	}
	if len(c.Ref) > lim.MaxRefNameBytes {
		return Command{}, protoErr("ref name longer than %d bytes", lim.MaxRefNameBytes)
	}
	if err := CheckRefName(c.Ref); err != nil {
		return Command{}, protoErr("invalid ref name %q: %v", clip(c.Ref), err)
	}
	return c, nil
}

func validID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func clip(s string) string {
	if len(s) > 64 {
		s = s[:64] + "..."
	}
	// Never echo control bytes back to the client or into a log.
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return '?'
		}
		return r
	}, s)
}

// CheckRefName applies git-check-ref-format(1) to a full ref name that must
// live under refs/: components are non-empty, do not start with "." and do not
// end with ".lock"; the name has no "..", no "@{", no ASCII control byte, no
// space, "~", "^", ":", "?", "*", "[" or "\", does not end with "/" or ".",
// and is not "@".
//
// Like git receive-pack, which checks the part after "refs/" as a ref name that
// is not one-level, it refuses "refs/stash" and "refs/x": a ref lives in at
// least a category and a name ("refs/heads/x").
func CheckRefName(name string) error {
	if !strings.HasPrefix(name, "refs/") || name == "refs/" {
		return errors.New("must start with refs/")
	}
	if !strings.Contains(strings.TrimPrefix(name, "refs/"), "/") {
		return errors.New("a ref directly under refs/ (one level)")
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return errors.New("ends with / or .")
	}
	if strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.Contains(name, "//") {
		return errors.New("contains .. or @{ or //")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 32 || c == 127 {
			return errors.New("control byte")
		}
		switch c {
		case ' ', '~', '^', ':', '?', '*', '[', '\\':
			return fmt.Errorf("forbidden byte %q", c)
		}
	}
	for _, comp := range strings.Split(name, "/") {
		if comp == "" || comp[0] == '.' || strings.HasSuffix(comp, ".lock") {
			return errors.New("bad component")
		}
	}
	return nil
}
