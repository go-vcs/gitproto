package receivepack

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/pktline"
)

func protoMsg(err error) (string, bool) {
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return pe.Msg, true
	}
	return "", false
}

func TestMaxRequestBytesBothSides(t *testing.T) {
	in := pktCommands([]string{"refs/heads/a", "refs/heads/b", "refs/heads/c"})
	n := int64(len(in))
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRequestBytes: n}); err != nil {
		t.Fatalf("a request of exactly the limit: %v", err)
	}
	_, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRequestBytes: n - 1})
	if m, ok := protoMsg(err); !ok || !strings.Contains(m, "exceeds") {
		t.Fatalf("one byte over: %v", err)
	}
}

// timeoutReader fails every read with a timeout, as a socket whose deadline
// fired a moment before the context's does.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

type timeoutReader struct{}

func (timeoutReader) Read([]byte) (int, error) { return 0, timeoutErr{} }

type plainErrReader struct{ err error }

func (r plainErrReader) Read([]byte) (int, error) { return 0, r.err }

func TestSocketTimeoutNearTheDeadlineIsARefusal(t *testing.T) {
	// 20 ms before the deadline: the source's timeout is the request's.
	_, err := Parse(pktline.NewReader(timeoutReader{}), Limits{Timeout: 20 * time.Millisecond})
	if m, ok := protoMsg(err); !ok || !strings.Contains(m, "time limit") {
		t.Fatalf("near the deadline: %v", err)
	}
	// Far from it, the timeout is the caller's own socket's, returned as read.
	_, err = Parse(pktline.NewReader(timeoutReader{}), Limits{Timeout: time.Hour})
	if _, ok := protoMsg(err); ok || !errors.As(err, new(timeoutErr)) {
		t.Fatalf("far from the deadline: %v", err)
	}
	// A failure that is not a timeout is never taken for one.
	boom := errors.New("boom")
	if _, err = Parse(pktline.NewReader(plainErrReader{boom}), Limits{Timeout: 20 * time.Millisecond}); !errors.Is(err, boom) {
		t.Fatalf("not a timeout: %v", err)
	}
}

func TestPushOptionsAreChargedToTheMemoryBudget(t *testing.T) {
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	w.Data([]byte(ZeroID + " " + idA + " refs/heads/a\x00report-status push-options"))
	w.Flush()
	w.Data([]byte("o=" + strings.Repeat("x", 98)))
	w.Flush()
	in := b.Bytes()
	// The smallest limit that holds the command alone.
	var base int64
	for l := int64(1); l < 1000; l++ {
		var c bytes.Buffer
		cw := pktline.NewWriter(&c)
		cw.Data([]byte(ZeroID + " " + idA + " refs/heads/a\x00report-status push-options"))
		cw.Flush()
		cw.Flush()
		if _, err := Parse(pktline.NewReader(bytes.NewReader(c.Bytes())), Limits{MaxMemoryBytes: l}); err == nil {
			base = l
			break
		}
	}
	if base == 0 {
		t.Fatal("no limit holds one command")
	}
	_, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: base + 50})
	if m, ok := protoMsg(err); !ok || !strings.Contains(m, "memory") {
		t.Fatalf("an option past the budget: %v", err)
	}
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: base + 200}); err != nil {
		t.Fatalf("an option within the budget: %v", err)
	}
}

func TestParseOfAPlainReader(t *testing.T) {
	req, err := Parse(pktline.NewReader(bytes.NewReader(pktCommands([]string{"refs/heads/a"}))), Limits{})
	if err != nil || len(req.Commands) != 1 || req.Commands[0].Ref != "refs/heads/a" {
		t.Fatalf("%v %+v", err, req)
	}
}
