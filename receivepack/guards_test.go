package receivepack

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// Each case names the refusal it expects by a fragment of its message, so a
// refusal that fires for another reason does not count.
func TestRefusalReasons(t *testing.T) {
	cmd := func(ref string) string { return ZeroID + " " + idA + " " + ref + "\x00report-status\n" }
	opts := func(caps string, lines ...string) []byte {
		return pkts(t, append([]string{ZeroID + " " + idA + " refs/heads/x\x00push-options" + caps + "\n", "<flush>"}, lines...)...)
	}
	cases := []struct {
		name string
		in   []byte
		lim  Limits
		want string
	}{
		{"shallow", pkts(t, "shallow "+idA+"\n", "<flush>"), Limits{}, "shallow"},
		{"push-cert", pkts(t, "push-cert\x00report-status\n", "<flush>"), Limits{}, "push-cert"},
		{"ref ends with dot", pkts(t, cmd("refs/heads/a."), "<flush>"), Limits{}, "ends with"},
		{"ref ends with slash", pkts(t, cmd("refs/heads/a/"), "<flush>"), Limits{}, "ends with"},
		{"agent without value", pkts(t, ZeroID+" "+idA+" refs/heads/x\x00agent\n", "<flush>"), Limits{}, "empty agent"},
		{"agent empty value", pkts(t, ZeroID+" "+idA+" refs/heads/x\x00agent=\n", "<flush>"), Limits{}, "empty agent"},
		{"agent control byte", pkts(t, ZeroID+" "+idA+" refs/heads/x\x00agent=a\x01b\n", "<flush>"), Limits{}, "non-printable"},
		{"agent high byte", pkts(t, ZeroID+" "+idA+" refs/heads/x\x00agent=a\x7fb\n", "<flush>"), Limits{}, "non-printable"},
		{"push option NUL", opts("", "a\x00b", "<flush>"), Limits{}, "NUL"},
		{"push option too long", opts("", "abcdef", "<flush>"), Limits{MaxPushOptionBytes: 5}, "push option longer"},
		{"push option delim", append(opts(""), "0001"...), Limits{}, "unexpected delim"},
		{"push options cut", opts("", "a=b"), Limits{}, "truncated"},
		{"too short", pkts(t, ZeroID+" "+idA+" \x00quiet\n", "<flush>"), Limits{}, "malformed command"},
		{"no space after old", pkts(t, ZeroID+"x"+idA+" refs/heads/x\x00quiet\n", "<flush>"), Limits{}, "malformed command"},
		{"no space after new", pkts(t, ZeroID+" "+idA+"xrefs/heads/x\x00quiet\n", "<flush>"), Limits{}, "malformed command"},
		{"ref with control byte", pkts(t, cmd("refs/heads/a\x01b"), "<flush>"), Limits{}, "invalid ref name \"refs/heads/a?b\""},
	}
	for _, c := range cases {
		_, err := parse(t, c.in, c.lim)
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Msg, c.want) {
			t.Errorf("%s: %v, want a refusal mentioning %q", c.name, err, c.want)
		}
	}
}

type failWriter struct{ after int }

func (f *failWriter) Write(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, errors.New("boom")
	}
	f.after--
	return len(p), nil
}

func TestWriteErrorsPropagate(t *testing.T) {
	rep := &Report{Results: []RefResult{{Ref: "refs/heads/a"}}}
	for _, caps := range []Capabilities{{ReportStatus: true}, {ReportStatus: true, SideBand64k: true}} {
		if err := WriteReport(&failWriter{}, caps, rep); err == nil {
			t.Errorf("%+v: write error swallowed", caps)
		}
	}
	// The outer flush of the side-band form is a write of its own.
	if err := WriteReport(&failWriter{after: 1}, Capabilities{ReportStatus: true, SideBand64k: true}, rep); err == nil {
		t.Error("outer flush error swallowed")
	}
	if err := Advertise(&failWriter{}, []AdvRef{{Name: "refs/heads/a", ID: idA}}, ""); err == nil {
		t.Error("advertise write error swallowed")
	}
	if err := Advertise(&failWriter{after: 1}, []AdvRef{{Name: "refs/heads/a", ID: idA}}, ""); err == nil {
		t.Error("advertise flush error swallowed")
	}
}

func TestAdvertiseRefusals(t *testing.T) {
	var b bytes.Buffer
	if Advertise(&b, nil, "a b") == nil || Advertise(&b, nil, "a\x7fb") == nil || Advertise(&b, nil, "a\x01") == nil {
		t.Error("bad agent advertised")
	}
	if Advertise(&b, []AdvRef{{Name: "refs/heads/x", ID: "abc"}}, "") == nil {
		t.Error("short id advertised")
	}
	if Advertise(&b, []AdvRef{{Name: "refs/heads/" + strings.Repeat("x", 70000), ID: idA}}, "") == nil {
		t.Error("oversized advertisement line accepted")
	}
	if Advertise(&b, []AdvRef{{Name: "refs/heads/x\n", ID: idA}}, "") == nil {
		t.Error("newline in name advertised")
	}
}

func TestSidebandMessage(t *testing.T) {
	var b bytes.Buffer
	if err := WriteSidebandMessage(&b, Capabilities{}, "hi"); err != nil || b.Len() != 0 {
		t.Fatalf("no side-band: wrote %q", b.Bytes())
	}
	if err := WriteSidebandMessage(&b, Capabilities{SideBand64k: true, Quiet: true}, "hi"); err != nil || b.Len() != 0 {
		t.Fatalf("quiet: wrote %q", b.Bytes())
	}
	if err := WriteSidebandMessage(&b, Capabilities{SideBand64k: true}, "hi\x00"); err != nil {
		t.Fatal(err)
	}
	if b.String() != "0008\x02hi " {
		t.Fatalf("got %q", b.String())
	}
}

func TestOneLineClipsAndCleans(t *testing.T) {
	if got := oneLine("a\x01b\x7fc"); got != "a b c" {
		t.Fatalf("%q", got)
	}
	if got := oneLine(strings.Repeat("x", 600)); len(got) != 512 {
		t.Fatalf("len %d", len(got))
	}
}
