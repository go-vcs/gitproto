package receivepack

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/go-vcs/gitproto/pktline"
)

// RefResult is the outcome of one command.
type RefResult struct {
	// Ref is the ref name of the command.
	Ref string
	// Err is "" when the update succeeded, else the reason shown to the
	// client ("ng <ref> <Err>"). It must be one line.
	Err string
	// Option lines of report-status-v2 for a successful command.
	// NewRef is the ref name when the update was rewritten to another ref.
	NewRef string
	// OldID, NewID are reported as "option old-oid"/"option new-oid" when
	// non-empty; ForcedUpdate as "option forced-update".
	OldID, NewID string
	ForcedUpdate bool
}

// Report is the whole outcome of a push.
type Report struct {
	// UnpackErr is "" for "unpack ok", else the reason after "unpack ".
	UnpackErr string
	Results   []RefResult
}

// OK reports whether the unpack and every command succeeded.
func (r *Report) OK() bool {
	if r.UnpackErr != "" {
		return false
	}
	for _, c := range r.Results {
		if c.Err != "" {
			return false
		}
	}
	return true
}

// RejectAll builds the report of a push refused as a whole (for atomic
// pushes, or when the pack was refused): "unpack <unpackErr>" (or ok) and
// "ng <ref> <reason>" for each command of req.
func RejectAll(req *Request, unpackErr, reason string) *Report {
	rep := &Report{UnpackErr: unpackErr}
	for _, c := range req.Commands {
		rep.Results = append(rep.Results, RefResult{Ref: c.Ref, Err: reason})
	}
	return rep
}

// oneLine makes s safe as a report message: single line, no control bytes,
// bounded.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if isControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > 512 {
		s = s[:512]
	}
	return s
}

// WriteReport writes the report-status (or report-status-v2) reply of
// gitprotocol-pack(5), in the form the client asked for in caps: nothing when
// the client did not ask for report-status; the body wrapped in side-band
// channel 1 (each inner pkt-line then a flush, itself wrapped) when
// side-band-64k was negotiated; a final flush-pkt in every case that writes.
func WriteReport(w io.Writer, caps Capabilities, rep *Report) error {
	if !caps.ReportStatus && !caps.ReportStatusV2 {
		return nil
	}
	var body bytes.Buffer
	in := pktline.NewWriter(&body)
	var werr error // first line the writer refused (too long); not sticky
	text := func(s string) {
		if err := in.Text(s); err != nil && werr == nil {
			werr = err
		}
	}
	if rep.UnpackErr == "" {
		text("unpack ok")
	} else {
		text("unpack " + oneLine(rep.UnpackErr))
	}
	for _, c := range rep.Results {
		// The client prints the ref on its terminal: no control byte, C1
		// controls included, may reach it.
		if strings.ContainsAny(c.Ref, " ") || strings.IndexFunc(c.Ref, isControl) >= 0 {
			return fmt.Errorf("receivepack: ref %q cannot be reported", c.Ref)
		}
		if c.Err != "" {
			text("ng " + c.Ref + " " + oneLine(c.Err))
			continue
		}
		text("ok " + c.Ref)
		if caps.ReportStatusV2 {
			if c.NewRef != "" {
				text("option refname " + oneLine(c.NewRef))
			}
			if c.OldID != "" {
				text("option old-oid " + oneLine(c.OldID))
			}
			if c.NewID != "" {
				text("option new-oid " + oneLine(c.NewID))
			}
			if c.ForcedUpdate {
				text("option forced-update")
			}
		}
	}
	// A line that does not fit a pkt-line (a ref name of 70 kB) is refused:
	// the report is never sent incomplete.
	if werr != nil {
		return fmt.Errorf("receivepack: report cannot be written: %w", werr)
	}
	in.Flush() // into a bytes.Buffer: cannot fail
	if !caps.SideBand64k {
		// The inner flush-pkt is the only one.
		_, err := w.Write(body.Bytes())
		return err
	}
	// Writer errors are sticky, so Flush reports a failed Sideband.
	out := pktline.NewWriter(w)
	out.Sideband(1, body.Bytes())
	return out.Flush()
}

// WriteSidebandMessage writes a human-readable progress/error message on
// side-band channel 2 ("remote: ..." on the client), if side-band-64k was
// negotiated and the client did not ask for quiet; it is a no-op otherwise.
//
// The client prints the message on its terminal, so msg is made safe first:
// the escape character, carriage return, every other control byte (C1 controls
// included) and invalid UTF-8 are replaced by '?'; only a newline and a tab
// pass. A message that names a ref or a user must not be able to move the
// cursor, clear the screen or rewrite the "remote:" prefix.
func WriteSidebandMessage(w io.Writer, caps Capabilities, msg string) error {
	if !caps.SideBand64k || caps.Quiet {
		return nil
	}
	return pktline.NewWriter(w).Sideband(2, []byte(terminalSafe(msg)))
}

// terminalSafe replaces what a terminal would interpret (see
// WriteSidebandMessage).
func terminalSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if isControl(r) {
			return '?'
		}
		return r
	}, s)
}
