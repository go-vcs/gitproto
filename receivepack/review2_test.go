package receivepack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/go-vcs/gitproto/pktline"
)

func TestCommandBytesIsTheSizeOfACommand(t *testing.T) {
	// commandBytes is the 64-bit size; a 32-bit Command is smaller (24), so the
	// charge there is an over-estimate, never an under-estimate.
	got := int(unsafe.Sizeof(Command{}))
	if got > commandBytes {
		t.Fatalf("commandBytes %d, a Command is %d bytes", commandBytes, got)
	}
	if unsafe.Sizeof(uintptr(0)) == 8 && got != commandBytes {
		t.Fatalf("commandBytes %d, a Command is %d bytes on 64-bit", commandBytes, got)
	}
}

// ---- terminal escapes through the report -------------------------------

func TestSidebandMessageCannotCarryATerminalEscape(t *testing.T) {
	for _, in := range []string{
		"\x1b[2J", "\x1b]0;title\x07", "a\rremote: forged", "\x1b\x1b", "\u009b2J", "\u009d0;x\u0007", "bad\xffutf8", "\x08\x08\x08",
	} {
		var b bytes.Buffer
		if err := WriteSidebandMessage(&b, Capabilities{SideBand64k: true}, "ref "+in+" refused\n"); err != nil {
			t.Fatal(err)
		}
		for _, c := range []string{"\x1b", "\r", "\x07", "\x08", "\u009b", "\u009d", "\xff"} {
			if bytes.Contains(b.Bytes()[5:], []byte(c)) {
				t.Errorf("%q: the client would receive %q in %q", in, c, b.Bytes())
			}
		}
		if !bytes.HasSuffix(b.Bytes(), []byte(" refused\n")) {
			t.Errorf("%q: the newline did not pass: %q", in, b.Bytes())
		}
	}
}

func TestReportRefusesAControlByteInARef(t *testing.T) {
	for _, ref := range []string{"refs/heads/a\x1b[2J", "refs/heads/a\rb", "refs/heads/a\u009bb", "refs/heads/a b", "refs/heads/a\x00b"} {
		rep := &Report{Results: []RefResult{{Ref: ref}}}
		if err := WriteReport(&bytes.Buffer{}, Capabilities{ReportStatus: true}, rep); err == nil {
			t.Errorf("%q: reported to the client", ref)
		}
	}
	for _, msg := range []string{"\x1b[2J", "\u009b2J", "a\rb"} {
		var b bytes.Buffer
		rep := &Report{UnpackErr: msg, Results: []RefResult{{Ref: "refs/heads/a", Err: msg}}}
		if err := WriteReport(&b, Capabilities{ReportStatus: true}, rep); err != nil {
			t.Fatal(err)
		}
		for _, c := range []string{"\x1b", "\r", "\u009b"} {
			if strings.Contains(b.String(), c) {
				t.Errorf("%q: the report carries %q: %q", msg, c, b.String())
			}
		}
	}
}

// ---- memory ------------------------------------------------------------

// pktCommands builds a command list of refs, each line one pkt-line.
func pktCommands(refs []string) []byte {
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for i, r := range refs {
		line := ZeroID + " " + idA + " " + r
		if i == 0 {
			line += "\x00report-status"
		}
		if err := w.Data([]byte(line)); err != nil {
			panic(err)
		}
	}
	w.Flush()
	return b.Bytes()
}

// slashRefs makes n refs of about size bytes whose every second byte is a '/':
// the shape that cost a table entry per two bytes of the request.
func slashRefs(n, size int) []string {
	var out []string
	for i := 0; i < n; i++ {
		var sb strings.Builder
		fmt.Fprintf(&sb, "refs/heads/%06d", i)
		for sb.Len() < size {
			sb.WriteString("/x")
		}
		out = append(out, sb.String())
	}
	return out
}

func TestParseMemoryIsBoundedByTheRequest(t *testing.T) {
	// 10000 refs of 800 bytes is an 8 MB request that almost reaches the
	// default MaxRequestBytes: 400 '/' per ref made 4 million table entries.
	in := pktCommands(slashRefs(9000, 800))
	lim := Limits{MaxRefNameBytes: 1024, MaxRequestBytes: int64(len(in)) + 1}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	req, err := Parse(pktline.NewReader(bytes.NewReader(in)), lim)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("a valid request: %v", err)
	}
	if len(req.Commands) != 9000 {
		t.Fatalf("%d commands", len(req.Commands))
	}
	alloc := int64(after.TotalAlloc - before.TotalAlloc)
	// The line copies (about the request), the Commands (doubling), the index.
	if bound := 3 * int64(len(in)); alloc > bound {
		t.Fatalf("Parse allocated %d bytes for a %d-byte request (bound %d)", alloc, len(in), bound)
	}
}

func TestParseChargesBytesBeforeAllocating(t *testing.T) {
	in := pktCommands(slashRefs(100, 600))
	// The lines alone are 60 kB: a memory limit under that is refused, and a
	// limit of the lines plus the Commands is not.
	req, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: 20_000})
	var pe *ProtocolError
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "memory") {
		t.Fatalf("under the limit: %v", err)
	}
	if req != nil {
		t.Fatalf("a refused request came back with a partial result: %d commands", len(req.Commands))
	}
	need := int64(100) * (600 + 90 + 2*commandBytes + 4)
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: need}); err != nil {
		t.Fatalf("a limit of %d bytes: %v", need, err)
	}
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: need / 2}); err == nil {
		t.Fatalf("half of it is accepted")
	}
}

func TestParseTimeIsThatOfASort(t *testing.T) {
	// Names with a 700-byte common prefix: a comparison costs the prefix.
	request := func(n int) []byte {
		var refs []string
		prefix := "refs/heads/" + strings.Repeat("a", 700)
		for i := 0; i < n; i++ {
			refs = append(refs, fmt.Sprintf("%s/%06d/x", prefix, (i*7919)%n))
		}
		return pktCommands(refs)
	}
	parse := func(in []byte) time.Duration {
		start := time.Now()
		if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxRefNameBytes: 1024, MaxRequestBytes: int64(len(in)) + 1}); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	// The growth, not the time: a fixed number of seconds measures the machine
	// (the race detector on a CI runner took 3.06 s). Four times the refs cost
	// Parse 4.0 to 4.3 times the time, with and without the race detector, and
	// 16.9 times with an insertion sort in place of the sort. The least of
	// several interleaved rounds drops what other processes add.
	const few, many, bound = 2250, 4 * 2250, 10
	inFew, inMany := request(few), request(many)
	tFew, tMany := parse(inFew), parse(inMany)
	for range 2 {
		tFew, tMany = min(tFew, parse(inFew)), min(tMany, parse(inMany))
	}
	t.Logf("%d refs: %v, %d refs: %v, ratio %.1f", few, tFew, many, tMany, float64(tMany)/float64(tFew))
	if tMany > bound*tFew {
		t.Fatalf("%v for %d refs, %v for %d: more than %d times", tMany, many, tFew, few, bound)
	}
}

// ---- conflicts, as the maps found them ---------------------------------

func TestConflictsAreFoundWhateverTheOrder(t *testing.T) {
	cases := []struct {
		refs []string
		want string // "" accepted
	}{
		{[]string{"refs/heads/a", "refs/heads/a/b"}, "is below"},
		{[]string{"refs/heads/a/b", "refs/heads/a"}, "is a directory"},
		{[]string{"refs/heads/a", "refs/heads/a-b", "refs/heads/a.b", "refs/heads/a/b/c"}, "is below"},
		{[]string{"refs/heads/a/b/c", "refs/heads/a-b", "refs/heads/a.b", "refs/heads/a"}, "is a directory"},
		{[]string{"refs/heads/a/b/c", "refs/heads/a/b"}, "is a directory"},
		{[]string{"refs/heads/a", "refs/heads/b", "refs/heads/a"}, "duplicate"},
		{[]string{"refs/heads/a", "refs/heads/ab", "refs/heads/a-b/c", "refs/heads/b/c"}, ""},
		{[]string{"refs/heads/a.b", "refs/heads/a/b", "refs/heads/a-b"}, ""},
	}
	for _, c := range cases {
		_, err := Parse(pktline.NewReader(bytes.NewReader(pktCommands(c.refs))), Limits{})
		if c.want == "" {
			if err != nil {
				t.Errorf("%q: %v", c.refs, err)
			}
			continue
		}
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Msg, c.want) {
			t.Errorf("%q: %v, want %q", c.refs, err, c.want)
		}
	}
}

// ---- fold --------------------------------------------------------------

func TestFoldCollisionSpellings(t *testing.T) {
	pairs := [][2]string{
		{"refs/heads/Main", "refs/heads/main"},
		{"refs/heads/\u00e9", "refs/heads/e\u0301"},
		{"refs/heads/stra\u00dfe", "refs/heads/STRASSE"},
		{"refs/heads/\u017f", "refs/heads/s"},
		{"refs/heads/\u0131", "refs/heads/I"},
		{"refs/heads/\u03c2", "refs/heads/\u03c3"},
		{"refs/heads/\u03a3", "refs/heads/\u03c2"},
		{"refs/heads/\u212a", "refs/heads/k"},
		{"refs/heads/a\u200cb", "refs/heads/ab"},
		{"refs/heads/a\u200db", "refs/heads/ab"},
		{"refs/heads/a\ufeffb", "refs/heads/ab"},
		{"refs/heads/a\u00adb", "refs/heads/ab"},
		{"refs/heads/a\u2060b", "refs/heads/ab"},
		{"refs/heads/a\ufe0fb", "refs/heads/ab"},
		{"refs/heads/a.", "refs/heads/a"},
		{"refs/heads/a./b", "refs/heads/a/c"},
		// a file and a directory once folded
		{"refs/heads/A", "refs/heads/a/b"},
		{"refs/heads/a/b", "refs/heads/A"},
		{"refs/heads/a\u200c", "refs/heads/a/b"},
		{"refs/heads/\u017f", "refs/heads/S/x"},
		{"refs/heads/a./x", "refs/heads/a"},
	}
	for _, p := range pairs {
		if FoldKey(p[0]) == "" {
			t.Fatalf("empty key for %q", p[0])
		}
		req := foldReq(p[0], p[1])
		a, b, ok, ferr := req.FoldCollision()
		if ferr != nil {
			t.Fatal(ferr)
		}
		if p[0] == "refs/heads/a./b" && p[1] == "refs/heads/a/c" {
			// two different files below one folded directory: not a collision
			if ok {
				t.Errorf("%q and %q collide as %q %q", p[0], p[1], a, b)
			}
			continue
		}
		if !ok || a != p[0] || b != p[1] {
			t.Errorf("%q and %q: collision %v (%q, %q)", p[0], p[1], ok, a, b)
		}
	}
	for _, p := range [][2]string{
		{"refs/heads/a", "refs/heads/b"},
		{"refs/heads/ab", "refs/heads/a-b"},
		{"refs/heads/a", "refs/heads/ab/c"},
		{"refs/heads/i", "refs/heads/\u0130x"},
		{"refs/heads/a.b", "refs/heads/ab"},
		{"refs/heads/a/b", "refs/heads/a/c"},
	} {
		req := foldReq(p[0], p[1])
		if a, b, ok, _ := req.FoldCollision(); ok {
			t.Errorf("%q and %q collide as %q %q", p[0], p[1], a, b)
		}
	}
	// The same ref twice is not a collision; a third spelling is found.
	req := foldReq("refs/heads/x", "refs/heads/x", "refs/heads/X")
	if a, b, ok, _ := req.FoldCollision(); !ok || a != "refs/heads/x" || b != "refs/heads/X" {
		t.Errorf("third spelling: %v %q %q", ok, a, b)
	}
}

func TestFoldKeyIsIdempotentAndSafe(t *testing.T) {
	for _, s := range []string{"refs/heads/\u00df", "refs/heads/\u0130", "refs/heads/\u1e9e", "refs/heads/\ufb01", "refs/heads/\u01c5", "refs/heads/\xff\xfe", ""} {
		k := FoldKey(s)
		if FoldKey(k) != k {
			t.Errorf("%q: key %q is not stable: %q", s, k, FoldKey(k))
		}
		if len(k) > 3*len(s)+3 {
			t.Errorf("%q: key of %d bytes for %d", s, len(k), len(s))
		}
	}
}

// ---- deadline ----------------------------------------------------------

func TestParseDeadlineOnAStalledConn(t *testing.T) {
	cli, srv := net.Pipe()
	defer cli.Close()
	defer srv.Close()
	go func() { // a first packet header, then silence
		srv.Write([]byte("00"))
	}()
	runtime.GC()
	base := runtime.NumGoroutine()
	start := time.Now()
	_, err := Parse(pktline.NewReader(cli), Limits{Timeout: 100 * time.Millisecond})
	var pe *ProtocolError
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "time limit") {
		t.Fatalf("a stalled request: %v", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("took %v", el)
	}
	for i := 0; i < 200 && runtime.NumGoroutine() > base; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base {
		t.Fatalf("%d goroutines, was %d", n, base)
	}
}

func TestParseCancelledOnAStalledConn(t *testing.T) {
	cli, srv := net.Pipe()
	defer cli.Close()
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := ParseContext(ctx, pktline.NewReader(cli), Limits{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

type spyConn struct {
	*bytes.Reader
	mu sync.Mutex
	dl []time.Time
}

func (s *spyConn) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.dl = append(s.dl, t)
	s.mu.Unlock()
	return nil
}

func TestParseLeavesNoReadDeadline(t *testing.T) {
	s := &spyConn{Reader: bytes.NewReader(pktCommands([]string{"refs/heads/a"}))}
	if _, err := Parse(pktline.NewReader(s), Limits{}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dl) < 2 || s.dl[0].IsZero() || !s.dl[len(s.dl)-1].IsZero() {
		t.Fatalf("deadlines %v: want one set, then cleared", s.dl)
	}
}

func TestParseChecksTheContextBetweenPackets(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ParseContext(ctx, pktline.NewReader(bytes.NewReader(pktCommands([]string{"refs/heads/a"}))), Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
}

func TestNegativeNewLimitsAreRefused(t *testing.T) {
	for _, l := range []Limits{{MaxMemoryBytes: -1}, {Timeout: -1}} {
		if l.Validate() == nil {
			t.Errorf("%+v accepted", l)
		}
	}
}
