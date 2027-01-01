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
//
// A delete may name a one-level ref ("refs/stash"), as git's receive-pack
// allows. A forge must treat the delete of such a ref that never existed as a
// no-op, not as an error, and never as the removal of a directory; Parse
// refuses "refs/@", "refs/heads" and "refs/tags" (any case) as such a delete.
package receivepack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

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
	// MaxMemoryBytes bounds what Parse holds in memory for the request: the
	// command lines, the Command values (counted twice, for the growth of the
	// slice), the index the conflict check sorts and the push options, then
	// what Request.FoldCollision builds. Every allocation is charged in
	// bytes to this one budget BEFORE it is made, except the transient copies
	// CheckRefName makes of one ref name that is not ASCII (under 64
	// times the name cumulatively, modelled at about 9-13 times live at once,
	// charged 24 times, the refusal of a name coming after that allocation;
	// under 64 KiB at the default MaxRefNameBytes, freed before the next name is read). A zero value is the
	// default, 64 MiB (finite whatever MaxRequestBytes is: a caller who
	// raises MaxRequestBytes raises this too).
	MaxMemoryBytes int64
	// Timeout bounds the whole of Parse, from the first byte to the last
	// push option (see ParseContext for what it can interrupt).
	Timeout time.Duration
}

// DefaultLimits are used for every zero field of Limits.
var DefaultLimits = Limits{
	MaxMemoryBytes:     64 << 20,
	MaxCommands:        10_000,
	MaxRefNameBytes:    1024,
	MaxPushOptions:     256,
	MaxPushOptionBytes: 4096,
	MaxRequestBytes:    8 << 20,
	Timeout:            30 * time.Second,
}

// commandBytes is the size of a Command (three string headers); a test holds
// it equal to unsafe.Sizeof(Command{}).
const commandBytes = 48

// budget is the one account Parse charges, in bytes, before each allocation.
type budget struct{ max, used int64 }

func (b *budget) charge(n int64) error {
	if n > b.max-b.used { // overflow-free
		return protoErr("request needs more than %d bytes of memory", b.max)
	}
	b.used += n
	return nil
}

// release gives back bytes charged for memory that is free again.
func (b *budget) release(n int64) { b.used = max(0, b.used-n) }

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
	if l.MaxMemoryBytes == 0 {
		l.MaxMemoryBytes = d.MaxMemoryBytes // finite, whatever MaxRequestBytes is
	}
	if l.Timeout == 0 {
		l.Timeout = d.Timeout
	}
	return l
}

// Validate refuses negative limits.
func (l Limits) Validate() error {
	if l.MaxCommands < 0 || l.MaxRefNameBytes < 0 || l.MaxPushOptions < 0 || l.MaxPushOptionBytes < 0 || l.MaxRequestBytes < 0 || l.MaxMemoryBytes < 0 || l.Timeout < 0 {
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

	// mem and deadline are the budget and the deadline of the Parse that made
	// the request, which FoldCollision draws on.
	mem      *budget
	deadline time.Time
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
// distinct here (as are refs that differ by ignorable code points or a
// trailing dot): Request.FoldCollision finds them, for a forge whose storage
// folds names. Transport failures are returned as read.
//
// Parse is ParseContext with a background context.
func Parse(r *pktline.Reader, lim Limits) (*Request, error) {
	return ParseContext(context.Background(), r, lim)
}

// ctxError is the error a Parse returns once ctx has ended: the Timeout of
// Limits (and a deadline of the caller's context) is a refusal of the request,
// a cancellation is the caller's own.
func ctxError(ctx context.Context) error {
	err := ctx.Err()
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		return errRequestTime
	}
	return err
}

var errRequestTime = protoErr("request not received within the time limit")

type readDeadliner interface{ SetReadDeadline(time.Time) error }

// noDeadline stands for a source that cannot be interrupted.
type noDeadline struct{}

func (noDeadline) SetReadDeadline(time.Time) error { return nil }

// bound arms the source of r with the context's deadline and moves it to the
// past when ctx ends, so that a blocked read returns; the returned function
// waits for that goroutine and leaves the source with NO read deadline (the
// previous one cannot be read back: the caller re-arms its own before reading
// the pack). A source without SetReadDeadline cannot be interrupted: ctx is
// checked between packets only.
func bound(ctx context.Context, src io.Reader) func() {
	var s readDeadliner = noDeadline{}
	if d, ok := src.(readDeadliner); ok {
		s = d
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = s.SetReadDeadline(dl)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	stop := context.AfterFunc(ctx, func() { defer wg.Done(); _ = s.SetReadDeadline(time.Unix(1, 0)) })
	return func() {
		if stop() {
			wg.Done()
		} else {
			wg.Wait()
		}
		_ = s.SetReadDeadline(time.Time{})
	}
}

// ParseContext is Parse bounded by ctx and by Limits.Timeout, whichever ends
// first, and by Limits.MaxMemoryBytes. A source with SetReadDeadline (a
// net.Conn) has its read deadline set to the deadline and moved to the past on
// cancellation, and is left with no read deadline when ParseContext returns; a
// source without one is only checked between packets, so a read that never
// returns never lets ParseContext return. No goroutine outlives the call. An
// expired deadline is a *ProtocolError; a cancellation is ctx.Err().
func ParseContext(ctx context.Context, r *pktline.Reader, lim Limits) (*Request, error) {
	if err := lim.Validate(); err != nil {
		return nil, err
	}
	lim = lim.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()
	defer bound(ctx, r.Source())()
	mem := &budget{max: lim.MaxMemoryBytes}
	start := r.Consumed()
	read := func() (pktline.Packet, error) {
		if err := ctxError(ctx); err != nil {
			return pktline.Packet{}, err
		}
		p, err := r.Read()
		if err != nil {
			// A read that failed because the context ended (the deadline
			// of the source IS the context's, and may fire a moment first)
			// is the context's error, not the source's.
			if cerr := ctxError(ctx); cerr != nil {
				return p, cerr
			}
			var te interface{ Timeout() bool }
			if dl, ok := ctx.Deadline(); ok && errors.As(err, &te) && te.Timeout() && time.Until(dl) < 50*time.Millisecond {
				return p, protoErr("request not received within the time limit")
			}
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

	req := &Request{mem: mem}
	req.deadline, _ = ctx.Deadline() // always set: WithTimeout above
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
		if len(req.Commands) >= lim.MaxCommands {
			return nil, protoErr("more than %d commands", lim.MaxCommands)
		}
		cmdText := line
		var caps []byte
		if first {
			var found bool
			cmdText, caps, found = cutNUL(line)
			if !found {
				return nil, protoErr("first command carries no capability list")
			}
		}
		// The line's copy (the capability list included: it is converted to
		// a string), the Command twice (the slice doubles when it grows) and
		// its entry of the sorted index below. Charged BEFORE the capability
		// list is read: a packet of spaces costs what it weighs.
		if err := mem.charge(int64(len(cmdText)+len(caps)) + 2*commandBytes + 4); err != nil {
			return nil, err
		}
		if first {
			if err := capsParser(string(caps), &req.Caps); err != nil {
				return nil, err
			}
		}
		// A NUL in a later command ends up in the ref name, which
		// CheckRefName refuses as a control byte.
		first = false
		cmd, err := parseCommand(string(cmdText), lim)
		if err != nil {
			return nil, err
		}
		req.Commands = append(req.Commands, cmd)
		if !cmd.Delete() {
			req.WantsPack = true
		}
	}
commandsDone:
	if err := checkConflicts(req.Commands, req.deadline); err != nil {
		return nil, err
	}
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
			// The text, and two string headers for the growth of the slice.
			if err := mem.charge(int64(len(opt)) + 32); err != nil {
				return nil, err
			}
			req.PushOptions = append(req.PushOptions, string(opt))
		}
	}
	// A deadline overrun is an error, never a late success: a source that
	// cannot be interrupted may have returned its last packet long after it.
	if overdue(req.deadline) {
		return nil, errRequestTime
	}
	return req, nil
}

// cmpRef orders names with '/' below every other byte: a name is then
// followed at once by every name below it ("a", "a/b", "a/b/c", then "a-b"
// and "a.b"), and equal names are adjacent. Nothing is allocated.
func cmpRef(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		x, y := a[i], b[i]
		if x == y {
			continue
		}
		if x == '/' {
			x = 0
		}
		if y == '/' {
			y = 0
		}
		if x != y {
			return cmp.Compare(x, y)
		}
		return cmp.Compare(a[i], b[i]) // a NUL against a '/': names have none
	}
	return cmp.Compare(len(a), len(b))
}

// below reports whether name is a descendant of dir ("a/b" of "a").
func below(name, dir string) bool {
	return len(name) > len(dir) && name[len(dir)] == '/' && strings.HasPrefix(name, dir)
}

// sortIndex is the sort of checkConflicts, behind a variable so that a test can
// count its comparisons: their number does not depend on the machine's load.
var sortIndex = slices.SortFunc[[]int32, int32]

// checkConflicts refuses two commands for the same ref and two commands whose
// refs are a file and a directory ("refs/heads/a" and "refs/heads/a/b"). It
// sorts an index of the commands (4 bytes each, charged with the command) and
// looks at neighbours only: no per-prefix table, so what it holds does not
// grow with the number of '/' in the names, and its time is that of the sort.
func checkConflicts(cmds []Command, deadline time.Time) error {
	idx := make([]int32, len(cmds))
	for i := range idx {
		idx[i] = int32(i)
	}
	sortIndex(idx, func(a, b int32) int { return cmpRef(cmds[a].Ref, cmds[b].Ref) })
	if overdue(deadline) {
		return errRequestTime
	}
	for k := 1; k < len(idx); k++ {
		ia, ib := idx[k-1], idx[k]
		a, b := cmds[ia].Ref, cmds[ib].Ref
		switch {
		case a == b:
			return protoErr("duplicate command for %q", clip(a))
		case below(b, a):
			if ib > ia {
				return protoErr("%q is below another command's ref", clip(b))
			}
			return protoErr("%q is a directory of another command's ref", clip(a))
		}
	}
	return nil
}

func cutNUL(b []byte) (before, after []byte, found bool) {
	for i, c := range b {
		if c == 0 {
			return b[:i], b[i+1:], true
		}
	}
	return b, nil, false
}

// capsParser is parseCaps behind a variable so that a test can see WHEN it runs
// (it must never run on a capability list the budget has not paid for).
var capsParser = parseCaps

func parseCaps(s string, c *Capabilities) error {
	seen := map[string]bool{}
	// Cut token by token: strings.Split allocated a 16-byte header per space.
	for rest := s; rest != ""; {
		var tok string
		tok, rest, _ = strings.Cut(rest, " ")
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
	if err := checkRefName(c.Ref, c.New == ZeroID); err != nil {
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
		if isControl(r) {
			return '?'
		}
		return r
	}, s)
}

// isControl reports a C0 control, DEL or a C1 control (U+0080 to U+009F, which
// some terminals read as an escape: U+009B is CSI), or invalid UTF-8.
func isControl(r rune) bool {
	return r < 32 || r == 127 || (r >= 0x80 && r <= 0x9f) || r == utf8.RuneError
}

// unassigned reports a code point that no general category of this build's
// Unicode tables (unicode.Version) holds: a Cn code point, noncharacters
// included.
func unassigned(r rune) bool {
	// unicode.C is "Other", which holds Cn (unassigned) with Cc, Cf, Co and Cs.
	return unicode.Is(unicode.C, r) && !unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs)
}

// CheckRefName applies git-check-ref-format(1) to a full ref name that must
// live under refs/: components are non-empty, do not start with "." and do not
// end with ".lock"; the name has no "..", no "@{", no ASCII control byte, no
// space, "~", "^", ":", "?", "*", "[" or "\", does not end with "/" or ".",
// and is not "@". To keep FoldKey sound and to hold on a file system that folds
// names (APFS, NTFS) it also refuses: a code point unassigned in the build's
// Unicode tables; a default-ignorable code point; a name that x/text would cut
// with a U+034F (a long run of combining marks; some starters count too); a
// component whose FOLDED form is empty, starts with ".", ends with ".lock" or
// is a reserved Windows device name (see badComponent), so "main.LOCK" is
// refused; the characters '"', '<', '>' and '|'; and a name longer than 65520
// bytes. It refuses every blank and separator (Zs, Zl, Zp), every format
// character (Cf), U+2800 and U+FFFC, which a file system keeps as a name that
// looks like another. It allocates, for a name that is not ASCII, under 64
// times the name cumulatively (56.9 measured, U+16126 at 10999 bytes; a name
// it then refuses is refused AFTER the allocation), modelled at about 9-13
// times live at once (not measured; 24 times is what Parse charges),
// uncharged and not retained.
//
// Like git receive-pack, which checks the part after "refs/" as a ref name that
// is not one-level, it refuses "refs/stash" and "refs/x": a ref lives in at
// least a category and a name ("refs/heads/x"). Parse allows a one-level name
// on a DELETE only, as git does (receive-pack.c, update(): check_refname_format
// (name + 5, is_null_oid(new_oid) ? REFNAME_ALLOW_ONELEVEL : 0)). Parse is
// stricter than git on that delete: it refuses "refs/@" (git refuses a name that
// is exactly "@") and the namespace roots "refs/heads" and "refs/tags", in any
// case. A forge must treat a one-level delete of a ref that never existed
// (refs/stash, say) as a no-op, not as an error and not as a request to remove
// a directory.
func CheckRefName(name string) error { return checkRefName(name, false) }

func checkRefName(name string, allowOneLevel bool) error {
	if len(name) > maxCheckedRefName {
		return errors.New("name longer than a pkt-line")
	}
	if !strings.HasPrefix(name, "refs/") || name == "refs/" {
		return errors.New("must start with refs/")
	}
	if rest := strings.TrimPrefix(name, "refs/"); !strings.Contains(rest, "/") {
		if !allowOneLevel {
			return errors.New("a ref directly under refs/ (one level)")
		}
		// git's check_or_sanitize_refname (refs.c) refuses a name that is
		// exactly "@", with or without REFNAME_ALLOW_ONELEVEL.
		if rest == "@" {
			return errors.New(`"refs/@": a component that is exactly "@"`)
		}
		// Stricter than git: a lone delete of a namespace root would remove
		// every ref under it on a forge that maps it to a directory.
		if strings.EqualFold(rest, "heads") || strings.EqualFold(rest, "tags") {
			return errors.New("a delete of a namespace root (refs/heads, refs/tags)")
		}
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return errors.New("ends with / or .")
	}
	if strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.Contains(name, "//") {
		return errors.New("contains .. or @{ or //")
	}
	// The client prints a ref on its terminal and WriteReport refuses a name
	// with a control (C0, DEL, C1), U+FFFD or invalid UTF-8: refuse it here,
	// before the push, not after it with no report to send.
	if strings.IndexFunc(name, isControl) >= 0 {
		return errors.New("control character, U+FFFD or invalid UTF-8")
	}
	// Fail closed: FoldKey folds with tables of the Unicode version this binary
	// was built with (unicode.Version). A code point those tables do not assign
	// (a later Unicode's letter, say) would not be folded, so a name using it
	// could alias a protected ref on a file system that knows it: refuse it.
	if strings.IndexFunc(name, unassigned) >= 0 {
		return errors.New("code point unassigned in Unicode " + unicode.Version + " (this build's tables)")
	}
	// A default-ignorable code point is refused outright (Unicode
	// DerivedCoreProperties.txt, Default_Ignorable_Code_Point): a file system
	// drops some of them and keeps others, so "main.<U+200B>lock" or
	// "<U+200B>.hidden" would be, on one, the lock file or a hidden file the
	// component rules refuse, and the rules cannot know which.
	if strings.IndexFunc(name, func(r rune) bool { return unicode.Is(defaultIgnorable, r) }) >= 0 {
		return errors.New("default-ignorable code point")
	}
	// Blanks, separators and format characters are not ignorable to a file
	// system: "main<U+00A0>" is another file that reads as "main", and U+2028 and
	// U+2029 break lines in a log. Zs, Zl, Zp, Cf, the braille blank and the
	// object replacement character are refused.
	if strings.IndexFunc(name, lookalikeBlank) >= 0 {
		return errors.New("blank, separator or format code point")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch c {
		case ' ', '~', '^', ':', '?', '*', '[', '\\', '"', '<', '>', '|':
			return fmt.Errorf("forbidden byte %q", c)
		}
	}
	// Component by component without a slice: strings.Split allocated a
	// 16-byte header per '/', eight times the size of a name of "/x/x/x...".
	for rest := name; ; {
		comp, tail, more := strings.Cut(rest, "/")
		if why := badComponent(comp); why != "" {
			return errors.New(why)
		}
		if !more {
			break
		}
		rest = tail
	}
	// The same rules on the FOLDED components, and the U+034F rule (see
	// foldRefusal), last because it is the only step that allocates.
	return foldRefusal(name)
}

// lookalikeBlank reports a Zs, Zl, Zp or Cf code point, U+2800 (braille blank)
// or U+FFFC (object replacement character).
func lookalikeBlank(r rune) bool {
	// ASCII is skipped: the space is refused with the other bytes of CheckRefName.
	return r >= 0x80 && (r == 0x2800 || r == 0xfffc || unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp, unicode.Cf))
}

// maxCheckedRefName bounds the name CheckRefName takes: the largest pkt-line
// (65520 bytes with its length). Git has no limit of its own but PATH_MAX.
const maxCheckedRefName = 65520

// badComponent returns why a ref component is refused, or "". It is applied to
// a component as written and to the same component folded, so a file system
// that makes "main.LOCK" the lock file of "main" cannot be used to block it.
//
// The rules are git-check-ref-format(1)'s (not empty, no leading '.', no
// ".lock" suffix, here whatever the case) and, for Windows, those of git's
// is_valid_win32_path (compat/mingw.c, under core.protectNTFS): no component
// that ends with '.', and none that is a reserved device name (AUX, CON,
// CONIN$, CONOUT$, COM1-9, LPT0-9, NUL, PRN), in any case, followed by spaces
// and then the end, a '.' (an extension) or a ':'. The characters '"', '<', '>'
// and '|' of that function are refused with the others in CheckRefName.
func badComponent(comp string) string {
	switch {
	case comp == "":
		return "empty component"
	case comp[0] == '.':
		return "component starts with ."
	case comp[len(comp)-1] == '.':
		return "component ends with ."
	case len(comp) >= 5 && strings.EqualFold(comp[len(comp)-5:], ".lock"):
		return "component ends with .lock"
	case reservedDeviceName(comp):
		return "component is a reserved Windows device name"
	}
	return ""
}

// portDigit returns the byte length of the digit that opens s: 1 for '0'-'9',
// 2 for a superscript one, two or three, 0 for anything else.
func portDigit(s string) int {
	switch {
	case s == "":
		return 0
	case s[0] >= '0' && s[0] <= '9':
		return 1
	case strings.HasPrefix(s, "¹"), strings.HasPrefix(s, "²"), strings.HasPrefix(s, "³"):
		return 2
	}
	return 0
}

// reservedDeviceName reports a component that starts with a reserved Windows
// device name, as is_valid_win32_path reads it.
func reservedDeviceName(comp string) bool {
	if len(comp) < 3 {
		return false
	}
	var n int
	switch {
	case strings.EqualFold(comp[:3], "aux"), strings.EqualFold(comp[:3], "con"),
		strings.EqualFold(comp[:3], "nul"), strings.EqualFold(comp[:3], "prn"):
		n = 3
		if strings.EqualFold(comp[:3], "con") {
			switch {
			case len(comp) >= 6 && strings.EqualFold(comp[:6], "conin$"):
				n = 6
			case len(comp) >= 7 && strings.EqualFold(comp[:7], "conout$"):
				n = 7
			}
		}
	case strings.EqualFold(comp[:3], "com"), strings.EqualFold(comp[:3], "lpt"):
		// COM0-9 and LPT0-9, and the superscript digits U+00B9, U+00B2 and
		// U+00B3 that Microsoft's naming documentation lists too (git lists
		// COM1-9 and LPT0-9 only; COM0 and the superscripts go beyond git).
		d := portDigit(comp[3:])
		if d == 0 {
			return false
		}
		n = 3 + d
	default:
		return false
	}
	rest := strings.TrimLeft(comp[n:], " ")
	return rest == "" || rest[0] == '.' || rest[0] == ':'
}
