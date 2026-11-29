package receivepack

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/pktline"
)

const (
	idA = "1111111111111111111111111111111111111111"
	idB = "2222222222222222222222222222222222222222"
)

func pkts(t testing.TB, lines ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for _, l := range lines {
		switch l {
		case "<flush>":
			w.Flush()
		default:
			w.Data([]byte(l))
		}
	}
	return b.Bytes()
}

func parse(t testing.TB, in []byte, lim Limits) (*Request, error) {
	return Parse(pktline.NewReader(bytes.NewReader(in)), lim)
}

func TestParseValid(t *testing.T) {
	in := pkts(t,
		ZeroID+" "+idA+" refs/heads/new\x00report-status-v2 side-band-64k quiet atomic ofs-delta push-options object-format=sha1 agent=git/2.50\n",
		idA+" "+idB+" refs/heads/main",
		idB+" "+ZeroID+" refs/tags/gone",
		"<flush>",
		"ci.skip", "topic=x\n", "<flush>")
	in = append(in, "PACK..."...)
	src := bytes.NewReader(in)
	req, err := Parse(pktline.NewReader(src), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Commands) != 3 || !req.Commands[0].Create() || !req.Commands[2].Delete() || req.Commands[1].Ref != "refs/heads/main" {
		t.Fatalf("commands: %+v", req.Commands)
	}
	c := req.Caps
	if !c.ReportStatusV2 || c.ReportStatus || !c.SideBand64k || !c.Quiet || !c.Atomic || !c.OfsDelta || !c.PushOptions || c.Agent != "git/2.50" {
		t.Fatalf("caps: %+v", c)
	}
	if len(req.PushOptions) != 2 || req.PushOptions[0] != "ci.skip" || req.PushOptions[1] != "topic=x" {
		t.Fatalf("push options: %q", req.PushOptions)
	}
	if !req.WantsPack {
		t.Fatal("WantsPack")
	}
	rest, _ := io.ReadAll(src)
	if string(rest) != "PACK..." {
		t.Fatalf("source not positioned at the pack: %q", rest)
	}
}

func TestParseDeleteOnlyWantsNoPack(t *testing.T) {
	req, err := parse(t, pkts(t, idA+" "+ZeroID+" refs/heads/x\x00report-status\n", "<flush>"), Limits{})
	if err != nil || req.WantsPack || !req.Caps.ReportStatus {
		t.Fatalf("%+v %v", req, err)
	}
}

func TestParseEOF(t *testing.T) {
	for name, in := range map[string][]byte{"empty": nil, "lone flush": pkts(t, "<flush>")} {
		if _, err := parse(t, in, Limits{}); err != io.EOF {
			t.Errorf("%s: %v, want io.EOF", name, err)
		}
	}
}

func TestParseRefusals(t *testing.T) {
	caps := "\x00report-status\n"
	cmd := func(old, new, ref string) string { return old + " " + new + " " + ref + caps }
	cases := map[string][]byte{
		"shallow":                pkts(t, "shallow "+idA+"\n", cmd(ZeroID, idA, "refs/heads/x"), "<flush>"),
		"push-cert":              pkts(t, "push-cert\x00report-status\n", "<flush>"),
		"no caps on first":       pkts(t, ZeroID+" "+idA+" refs/heads/x\n", "<flush>"),
		"unknown capability":     pkts(t, ZeroID+" "+idA+" refs/heads/x\x00frobnicate\n", "<flush>"),
		"side-band small":        pkts(t, ZeroID+" "+idA+" refs/heads/x\x00side-band\n", "<flush>"),
		"sha256":                 pkts(t, ZeroID+" "+idA+" refs/heads/x\x00object-format=sha256\n", "<flush>"),
		"duplicate capability":   pkts(t, ZeroID+" "+idA+" refs/heads/x\x00atomic atomic\n", "<flush>"),
		"value on flag":          pkts(t, ZeroID+" "+idA+" refs/heads/x\x00atomic=1\n", "<flush>"),
		"short id":               pkts(t, "1234 "+idA+" refs/heads/x"+caps, "<flush>"),
		"uppercase id":           pkts(t, strings.Repeat("A", 40)+" "+idB+" refs/heads/x"+caps, "<flush>"),
		"create and delete":      pkts(t, cmd(ZeroID, ZeroID, "refs/heads/x"), "<flush>"),
		"HEAD":                   pkts(t, cmd(ZeroID, idA, "HEAD"), "<flush>"),
		"dotdot":                 pkts(t, cmd(ZeroID, idA, "refs/heads/a..b"), "<flush>"),
		"lock":                   pkts(t, cmd(ZeroID, idA, "refs/heads/a.lock"), "<flush>"),
		"hidden component":       pkts(t, cmd(ZeroID, idA, "refs/heads/.x"), "<flush>"),
		"space":                  pkts(t, cmd(ZeroID, idA, "refs/heads/a b"), "<flush>"),
		"control":                pkts(t, cmd(ZeroID, idA, "refs/heads/a\x01b"), "<flush>"),
		"trailing slash":         pkts(t, cmd(ZeroID, idA, "refs/heads/a/"), "<flush>"),
		"duplicate ref":          pkts(t, cmd(ZeroID, idA, "refs/heads/x"), idA+" "+idB+" refs/heads/x", "<flush>"),
		"NUL in later command":   pkts(t, cmd(ZeroID, idA, "refs/heads/x"), idA+" "+idB+" refs/heads/y\x00z", "<flush>"),
		"delim in list":          append(pkts(t, cmd(ZeroID, idA, "refs/heads/x")), "0001"...),
		"truncated (no flush)":   pkts(t, cmd(ZeroID, idA, "refs/heads/x")),
		"bad pkt length":         []byte("zzzz"),
		"push-options truncated": pkts(t, ZeroID+" "+idA+" refs/heads/x\x00push-options\n", "<flush>", "a=b"),
	}
	for name, in := range cases {
		_, err := parse(t, in, Limits{})
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			t.Errorf("%s: %v, want *ProtocolError", name, err)
		}
	}
}

func TestParseLimits(t *testing.T) {
	var many []string
	for i := 0; i < 5; i++ {
		l := idA + " " + idB + " refs/heads/b" + string(rune('a'+i))
		if i == 0 {
			l += "\x00push-options"
		}
		many = append(many, l)
	}
	many = append(many, "<flush>", "a", "b", "c", "<flush>")
	for name, lim := range map[string]Limits{
		"commands":       {MaxCommands: 4},
		"push options":   {MaxPushOptions: 2},
		"option bytes":   {MaxPushOptionBytes: 0, MaxRequestBytes: 100},
		"ref name bytes": {MaxRefNameBytes: 5},
	} {
		if _, err := parse(t, pkts(t, many...), lim); err == nil {
			t.Errorf("%s: no refusal", name)
		}
	}
	if (Limits{MaxCommands: -1}).Validate() == nil {
		t.Error("negative limit accepted")
	}
}

func TestReportGolden(t *testing.T) {
	rep := &Report{Results: []RefResult{
		{Ref: "refs/heads/a", OldID: idA, NewID: idB, ForcedUpdate: true},
		{Ref: "refs/heads/b", Err: "protected branch\nsecond line"},
	}}
	var b bytes.Buffer
	if err := WriteReport(&b, Capabilities{ReportStatus: true}, rep); err != nil {
		t.Fatal(err)
	}
	want := "000eunpack ok\n0014ok refs/heads/a\n" + "0031ng refs/heads/b protected branch second line\n" + "0000"
	if b.String() != want {
		t.Fatalf("v1:\n%q\nwant\n%q", b.String(), want)
	}
	b.Reset()
	WriteReport(&b, Capabilities{ReportStatusV2: true}, rep)
	if !strings.Contains(b.String(), "option old-oid "+idA) || !strings.Contains(b.String(), "option forced-update") {
		t.Fatalf("v2: %q", b.String())
	}
	b.Reset()
	WriteReport(&b, Capabilities{ReportStatus: true, SideBand64k: true}, rep)
	r := pktline.NewReader(&b)
	p, _ := r.Read()
	if p.Data[0] != 1 {
		t.Fatalf("not on band 1: %q", p.Data)
	}
	if !bytes.HasSuffix(b.Bytes(), []byte("0000")) {
		t.Fatalf("no outer flush: %q", b.Bytes())
	}
	b.Reset()
	WriteReport(&b, Capabilities{}, rep)
	if b.Len() != 0 {
		t.Fatal("wrote a report nobody asked for")
	}
	if err := WriteReport(&b, Capabilities{ReportStatus: true}, &Report{Results: []RefResult{{Ref: "refs/heads/a b"}}}); err == nil {
		t.Fatal("ref with a space was reported")
	}
}

func TestRejectAllAndOK(t *testing.T) {
	req := &Request{Commands: []Command{{Ref: "refs/heads/a"}, {Ref: "refs/heads/b"}}}
	rep := RejectAll(req, "", "atomic push failed")
	if rep.OK() || len(rep.Results) != 2 || rep.Results[1].Err == "" {
		t.Fatalf("%+v", rep)
	}
	if !(&Report{Results: []RefResult{{Ref: "x"}}}).OK() {
		t.Fatal("OK")
	}
	if (&Report{UnpackErr: "bad pack"}).OK() {
		t.Fatal("unpack error is OK")
	}
}

func TestAdvertise(t *testing.T) {
	var b bytes.Buffer
	if err := Advertise(&b, nil, "gitproto/0"); err != nil {
		t.Fatal(err)
	}
	r := pktline.NewReader(&b)
	p, _ := r.Read()
	if !strings.HasPrefix(string(p.Data), ZeroID+" capabilities^{}\x00report-status") || !strings.Contains(string(p.Data), "agent=gitproto/0") {
		t.Fatalf("%q", p.Data)
	}
	if p, _ := r.Read(); p.Kind != pktline.Flush {
		t.Fatal("no flush")
	}
	if Advertise(io.Discard, []AdvRef{{Name: "refs/heads/x", ID: "zz"}}, "") == nil {
		t.Fatal("bad id advertised")
	}
}
