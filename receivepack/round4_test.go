package receivepack

// Regression tests for round 4 of the security review of this package.
//
// Bibliography, opened for this change: UAX #15 (Stream-Safe Text Format,
// section 13: a non-starter run is cut after 30 code points by U+034F, and
// x/text does not reorder across it); the APFS behaviour is observed with the
// oracle below (it refuses 32 non-starters and more with EILSEQ).

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/gitproto/pktline"
)

// foldReq builds a Request that FoldCollision accepts without going through
// Parse (a test of the fold, not of the parser: Parse refuses duplicates), with
// a generous budget and deadline.
func foldReq(refs ...string) *Request {
	req := &Request{mem: &budget{max: DefaultLimits.MaxMemoryBytes}, deadline: time.Now().Add(time.Hour)}
	for _, r := range refs {
		req.Commands = append(req.Commands, Command{Ref: r})
	}
	return req
}

const (
	r4acute = "́" // ccc 230
	r4below = "̣" // ccc 220
)

// ---- R4-1: runs of non-starters ---------------------------------------------

// The pairs of the review: canonically equivalent on APFS (one file) as long as
// the run holds fewer than 32 non-starters; x/text cuts a run after 30 and does
// not reorder across the cut, so the keys differ.
func r4Pairs() [][2]string {
	acute, below := r4acute, r4below
	rep := strings.Repeat
	return [][2]string{
		{"e" + rep(acute, 30) + below, "e" + below + rep(acute, 30)},
		{"e" + rep(acute, 31) + below, "e" + below + rep(acute, 31)},
		{"e" + rep(acute, 29) + below, "e" + below + rep(acute, 29)}, // 30: allowed
		{"e" + rep(acute, 40) + below + "x", "e" + below + rep(acute, 40) + "x"},
		{"é" + rep(acute, 30) + below, "e" + below + rep(acute, 31)},
		{"é" + rep(acute, 29) + below, "E" + below + rep(acute, 30)},
		{"ẹ" + rep(acute, 30), "e" + rep(acute, 30) + below},
		{"main" + rep(acute, 30) + below, "MAIN" + below + rep(acute, 30)},
		{"a" + rep(acute, 30) + "ͅ", "aͅ" + rep(acute, 30)},
	}
}

// TestLongMarkRunsAreRefused: a ref name with more than 30 consecutive
// non-starters is refused by CheckRefName and by Parse; 30 are accepted.
func TestLongMarkRunsAreRefused(t *testing.T) {
	refused := []bool{true, true, false, true, true, true, true, true, true}
	for i, p := range r4Pairs() {
		for _, s := range p {
			ref := "refs/heads/" + s
			err := CheckRefName(ref)
			if refused[i] && err == nil {
				t.Errorf("pair %d: %+q accepted", i, s)
			}
			if !refused[i] && err != nil {
				t.Errorf("pair %d: %+q refused: %v", i, s, err)
			}
			_, perr := Parse(pktline.NewReader(bytes.NewReader(pktCommands([]string{ref}))), Limits{})
			if (perr == nil) == refused[i] {
				t.Errorf("pair %d: Parse(%+q) = %v, refused=%v", i, s, perr, refused[i])
			}
		}
	}
	// The window, exactly: 30 marks accepted, 31 refused, after a starter.
	for n, want := range map[int]bool{29: false, 30: false, 31: true, 32: true, 100: true} {
		err := CheckRefName("refs/heads/e" + strings.Repeat(r4acute, n))
		if (err != nil) != want {
			t.Errorf("%d marks after a starter: refused=%v, want %v (%v)", n, err != nil, want, err)
		}
	}
	for _, tc := range []struct {
		name, s string
		want    bool
	}{
		{"a starter ends the run", "e" + strings.Repeat(r4acute, 20) + "x" + strings.Repeat(r4acute, 20), false},
		{"a decomposed starter ends the run (e + acute, then 20 marks)", "e" + strings.Repeat(r4acute, 20) + "é" + strings.Repeat(r4acute, 20), false},
		{"a decomposed mark counts (acute x 20, U+0344 x 6)", "e" + strings.Repeat(r4acute, 20) + strings.Repeat("̈́", 6), true},
		{"U+0344 is two non-starters: 15 are 30", strings.Repeat("̈́", 15), false},
		{"U+0344 is two non-starters: 16 are 32", strings.Repeat("̈́", 16), true},
		{"an ignorable does not end the run", strings.Repeat(r4acute, 15) + "​" + strings.Repeat(r4acute, 16), true},
		{"a slash ends the run", strings.Repeat(r4acute, 20) + "/" + strings.Repeat(r4acute, 20), false},
	} {
		err := CheckRefName("refs/heads/x" + tc.s)
		if (err != nil) != tc.want {
			t.Errorf("%s: refused=%v, want %v (%v)", tc.name, err != nil, tc.want, err)
		}
	}
}

// TestFoldKeyAgainstTheFileSystemLongMarks: the oracle on runs of non-starters
// of every length around the limit, in several orders. Where the file system
// stores two spellings as one file, either CheckRefName refuses one of them or
// the keys are equal (0 missed). The pairs of the review are in it.
func TestFoldKeyAgainstTheFileSystemLongMarks(t *testing.T) {
	dir := fsOracleDir(t)
	pairs := r4Pairs()
	rep := strings.Repeat
	for n := 20; n <= 40; n++ {
		pairs = append(pairs,
			[2]string{"e" + rep(r4acute, n) + r4below, "e" + r4below + rep(r4acute, n)},
			[2]string{"E" + rep(r4acute, n) + r4below, "e" + r4below + rep(r4acute, n)},
			[2]string{"e" + rep(r4acute, n) + "ͅ", "eͅ" + rep(r4acute, n)},
			[2]string{"é" + rep(r4acute, n) + r4below, "e" + r4below + rep(r4acute, n+1)},
			[2]string{"x" + rep(r4acute+r4below, n/2), "x" + rep(r4below+r4acute, n/2)},
		)
	}
	var aliases, refused, missed, pairsRefusedByFS int
	for i, p := range pairs {
		owner, err := fsPut(dir, p[0], "a")
		if err != nil {
			if strings.Contains(err.Error(), "illegal byte sequence") {
				pairsRefusedByFS++
				continue
			}
			t.Fatalf("pair %d: %v", i, err)
		}
		_ = owner
		got, err := fsPut(dir, p[1], "b")
		if err != nil {
			if strings.Contains(err.Error(), "illegal byte sequence") {
				pairsRefusedByFS++
			} else {
				t.Fatalf("pair %d: %v", i, err)
			}
			_ = os.Remove(filepath.Join(dir, p[0]))
			continue
		}
		oneFile := got == "a"
		_ = os.Remove(filepath.Join(dir, p[0]))
		if !oneFile {
			_ = os.Remove(filepath.Join(dir, p[1]))
			continue
		}
		aliases++
		ra, rb := "refs/heads/"+p[0], "refs/heads/"+p[1]
		if CheckRefName(ra) != nil || CheckRefName(rb) != nil {
			refused++
			continue
		}
		if FoldKey(ra) != FoldKey(rb) {
			missed++
			t.Errorf("MISSED ALIAS: %+q and %+q are one file here, both accepted, keys differ", p[0], p[1])
		}
	}
	t.Logf("%d pairs, %d aliases here, %d of them refused by CheckRefName, %d missed, %d refused by the file system (EILSEQ)", len(pairs), aliases, refused, missed, pairsRefusedByFS)
	if aliases == 0 {
		t.Fatal("no alias: not the oracle it should be")
	}
}

// ---- R4-2: a deadline overrun is an error -----------------------------------

type slowTail struct {
	data  []byte
	tail  int // bytes held back
	delay time.Duration
	slept bool
}

func (s *slowTail) Read(p []byte) (int, error) {
	if len(s.data) == 0 {
		return 0, io.EOF
	}
	if len(s.data) <= s.tail && !s.slept {
		s.slept = true
		time.Sleep(s.delay)
	}
	n := len(s.data)
	if n > s.tail && s.tail > 0 {
		n -= s.tail
	}
	n = copy(p, s.data[:min(n, len(p))])
	s.data = s.data[n:]
	return n, nil
}

// TestParseLateSuccessIsAnError: a source that cannot be interrupted returns
// its last packet after the deadline; Parse used to return the request.
func TestParseLateSuccessIsAnError(t *testing.T) {
	in := pktCommands([]string{"refs/heads/a"})
	src := &slowTail{data: in, tail: 4, delay: 200 * time.Millisecond} // hold the final flush
	req, err := Parse(pktline.NewReader(src), Limits{Timeout: 30 * time.Millisecond})
	var pe *ProtocolError
	if req != nil || !errors.As(err, &pe) {
		t.Fatalf("a request accepted after its deadline: req=%v err=%v", req != nil, err)
	}
}

// TestParseLateSuccessAfterPushOptions: the same with push options, whose last
// packet (the flush) is the one held back.
func TestParseLateSuccessAfterPushOptions(t *testing.T) {
	line := ZeroID + " " + idA + " refs/heads/a\x00report-status push-options"
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for _, d := range []string{line} {
		if err := w.Data([]byte(d)); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Flush()
	_ = w.Data([]byte("opt=1"))
	_ = w.Flush()
	src := &slowTail{data: b.Bytes(), tail: 4, delay: 200 * time.Millisecond}
	req, err := Parse(pktline.NewReader(src), Limits{Timeout: 30 * time.Millisecond})
	var pe *ProtocolError
	if req != nil || !errors.As(err, &pe) {
		t.Fatalf("a request accepted after its deadline: req=%v err=%v", req != nil, err)
	}
}

// slowEvery sleeps before every read.
type slowEvery struct {
	r io.Reader
	d time.Duration
}

func (s *slowEvery) Read(p []byte) (int, error) {
	time.Sleep(s.d)
	return s.r.Read(p)
}

// TestParseStopsReadingOnceTheDeadlineHasPassed: a source that cannot be
// interrupted is checked between packets: the request is abandoned at the
// first packet after the deadline, not read to its end.
func TestParseStopsReadingOnceTheDeadlineHasPassed(t *testing.T) {
	var refs []string
	for i := 0; i < 100; i++ {
		refs = append(refs, "refs/heads/b"+strings.Repeat("x", i))
	}
	src := &slowEvery{r: bytes.NewReader(pktCommands(refs)), d: 15 * time.Millisecond}
	start := time.Now()
	_, err := Parse(pktline.NewReader(src), Limits{Timeout: 40 * time.Millisecond})
	var pe *ProtocolError
	if !errors.As(err, &pe) {
		t.Fatalf("%v", err)
	}
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Errorf("read for %v after a 40ms deadline: the request was read to its end", el)
	}
}

// moveClock makes clockNow say "before deadline" for the first n calls and
// "after" from then on; it returns the calls made.
func moveClock(t *testing.T, deadline time.Time, n int) *int {
	t.Helper()
	calls := new(int)
	old := clockNow
	t.Cleanup(func() { clockNow = old })
	clockNow = func() time.Time {
		*calls++
		if *calls <= n {
			return deadline.Add(-time.Hour)
		}
		return deadline.Add(time.Hour)
	}
	return calls
}

// TestFoldCollisionDeadlineAtEveryPhase: the deadline passes after the n-th
// look at the clock, for every n of a whole call: the call is an error whenever
// the clock said "late" at any point (never a late answer), and a success only
// when it never did.
func TestFoldCollisionDeadlineAtEveryPhase(t *testing.T) {
	var refs []string
	for i := 0; i < 700; i++ { // many refs: the clock is read once per ref, then around the sort and the scan (the sort itself never reads it)
		refs = append(refs, "refs/heads/b"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+strings.Repeat("y", i/26))
	}
	deadline := time.Now().Add(time.Hour)
	run := func(n int) (calls int, err error) {
		req := foldReq(refs...)
		req.deadline = deadline
		c := moveClock(t, deadline, n)
		_, _, _, err = req.FoldCollision()
		return *c, err
	}
	total, err := run(1 << 30)
	if err != nil {
		t.Fatalf("no deadline passed: %v", err)
	}
	if total < len(refs)+1 {
		t.Fatalf("only %d looks at the clock for %d commands", total, len(refs))
	}
	var pe *ProtocolError
	for n := 0; n < total; n++ {
		if _, err := run(n); !errors.As(err, &pe) {
			t.Fatalf("the deadline passed after %d of %d looks at the clock: %v", n, total, err)
		}
	}
}

// TestCheckConflictsDeadline: the same for the conflict check of Parse.
func TestCheckConflictsDeadline(t *testing.T) {
	var cmds []Command
	for i := 0; i < 700; i++ {
		cmds = append(cmds, Command{Ref: "refs/heads/" + strings.Repeat("z", i/26) + string(rune('a'+i%26))})
	}
	deadline := time.Now().Add(time.Hour)
	c := moveClock(t, deadline, 1<<30)
	if err := checkConflicts(cmds, deadline); err != nil {
		t.Fatal(err)
	}
	total := *c
	if total < 1 {
		t.Fatalf("%d looks at the clock", total)
	}
	var pe *ProtocolError
	for n := 0; n < total; n++ {
		moveClock(t, deadline, n)
		if err := checkConflicts(cmds, deadline); !errors.As(err, &pe) {
			t.Fatalf("the deadline passed after %d of %d looks: %v", n, total, err)
		}
	}
}

// ---- R4-3: no fresh budget --------------------------------------------------

// The hand-built Request is refused: see TestFoldCollisionRefusesAHandBuiltRequest
// (round3_test.go). A copy of a parsed Request keeps its budget, so the
// operator's limit still applies to it.
func TestFoldCollisionOfACopyKeepsTheBudget(t *testing.T) {
	var refs []string
	for i := 0; i < 2000; i++ {
		refs = append(refs, "refs/heads/"+strings.Repeat("é", 400)+string(rune('a'+i%26))+strings.Repeat("x", i/26+1))
	}
	in := pktCommands(refs)
	lim := Limits{MaxMemoryBytes: int64(len(in)) + 2000*150, MaxRequestBytes: int64(len(in)) + 1, Timeout: time.Hour}
	req, err := Parse(pktline.NewReader(bytes.NewReader(in)), lim)
	if err != nil {
		t.Fatal(err)
	}
	// The memory refusal is asserted, not any error: Parse's own time limit
	// (30 s) would also refuse, and hide a copy that got a fresh budget.
	req.deadline = time.Now().Add(time.Hour)
	_, _, _, err = req.FoldCollision()
	if err == nil || !strings.Contains(err.Error(), "bytes of memory") {
		t.Fatalf("the operator's budget did not refuse the fold (shape too small?): %v", err)
	}
	cp := *req
	cp.deadline = time.Now().Add(time.Hour)
	_, _, _, err = cp.FoldCollision()
	if err == nil || !strings.Contains(err.Error(), "bytes of memory") {
		t.Errorf("a copy of the Request did not keep the budget: %v", err)
	}
}

// ---- R4-4: charge before work, seen in the ORDER -----------------------------

// TestParseChargesBeforeParsingTheCapabilityList: parseCaps must not run on a
// list the budget refused. Measuring allocations did not see the order (the
// round-4 mutant that moved the charge after parseCaps stayed green); the
// parser is called through capsParser, which this test replaces.
func TestParseChargesBeforeParsingTheCapabilityList(t *testing.T) {
	cmd := ZeroID + " " + idA + " refs/heads/a"
	line := cmd + "\x00" + strings.Repeat(" ", 4096) + "report-status"
	in := pktCmdsRaw(t, line)
	old := capsParser
	t.Cleanup(func() { capsParser = old })
	calls := 0
	capsParser = func(s string, c *Capabilities) error { calls++; return old(s, c) }

	// A budget the line does not fit in: refused, parseCaps never called.
	_, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{MaxMemoryBytes: 1024})
	var pe *ProtocolError
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "memory") {
		t.Fatalf("a 1 KiB budget: %v", err)
	}
	if calls != 0 {
		t.Fatalf("parseCaps ran %d time(s) on a capability list the budget refused", calls)
	}
	// The same line with room: parseCaps runs once (the hook is live).
	if _, err := Parse(pktline.NewReader(bytes.NewReader(in)), Limits{}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("parseCaps ran %d time(s) with room", calls)
	}
}
