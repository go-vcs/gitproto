package main

import (
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func ev(action, test string) string {
	return `{"Action":"` + action + `","Package":"p","Test":"` + test + `"}` + "\n"
}

func TestVerdict(t *testing.T) {
	for _, c := range []struct {
		name   string
		input  string
		want   []string
		expect []string
	}{
		{"all pass", ev("pass", "A") + ev("pass", "A/x"), []string{"A", "A/x"}, nil},
		{"missing", ev("pass", "A"), []string{"A", "A/x"}, []string{"A/x: missing (did not run)"}},
		{"renamed", ev("pass", "B"), []string{"A"}, []string{"A: missing (did not run)"}},
		{"subtest skip under passing parent", ev("skip", "A/x") + ev("pass", "A"), []string{"A", "A/x"}, []string{"A/x: skip, want pass"}},
		{"fail", ev("fail", "A/x") + ev("fail", "A"), []string{"A", "A/x"}, []string{"A: fail, want pass", "A/x: fail, want pass"}},
		{"unexpected subtest skip", ev("skip", "A/y") + ev("pass", "A"), []string{"A"}, []string{"A/y: skip (not in the expected list)"}},
		{"2+0 compensation", ev("pass", "A") + ev("pass", "A/x") + ev("pass", "A/y"), []string{"A", "A/x", "B"}, []string{"B: missing (did not run)"}},
		{"build noise ignored", "# pkg\nbuild failed\n" + ev("pass", "A"), []string{"A"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := verdict(strings.NewReader(c.input), io.Discard, c.want)
			if !reflect.DeepEqual(got, c.expect) {
				t.Fatalf("verdict = %q, want %q", got, c.expect)
			}
		})
	}
}

func evp(action, pkg, test string) string {
	return `{"Action":"` + action + `","Package":"` + pkg + `","Test":"` + test + `"}` + "\n"
}

func TestVerdictSticky(t *testing.T) {
	for _, c := range []struct {
		name   string
		input  string
		want   []string
		expect []string
	}{
		{"pass after skip", ev("skip", "A") + ev("pass", "A"), []string{"A"}, []string{"A: 2 terminal events, want 1"}},
		{"pass after fail", ev("fail", "A") + ev("pass", "A"), []string{"A"}, []string{"A: 2 terminal events, want 1"}},
		{"pass twice", ev("pass", "A") + ev("pass", "A"), []string{"A"}, []string{"A: 2 terminal events, want 1"}},
		{"unexpected twice", ev("pass", "A") + ev("pass", "B") + ev("pass", "B"), []string{"A"}, []string{"B: pass (not in the expected list)"}},
		{"two packages one skips", evp("pass", "a", "TestX") + evp("skip", "b", "TestX"), []string{"TestX"}, []string{"b TestX: skip, want pass"}},
		{"two packages one lacks it", evp("pass", "a", "TestX") + evp("pass", "b", "TestY"), []string{"TestX"}, []string{"b TestX: missing (did not run)"}},
		{"two packages both pass", evp("pass", "a", "TestX") + evp("pass", "b", "TestX"), []string{"TestX"}, nil},
		{"empty stream", "", []string{"A"}, []string{"A: missing (did not run)"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := verdict(strings.NewReader(c.input), io.Discard, c.want)
			if !reflect.DeepEqual(got, c.expect) {
				t.Fatalf("verdict = %q, want %q", got, c.expect)
			}
		})
	}
}

// A line over the scanner's 1 MiB bound is red, and the reader keeps draining
// so the writer (go test) is never blocked: the write completes.
func TestVerdictLongLineIsRedAndDrains(t *testing.T) {
	pr, pw := io.Pipe()
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		_, _ = io.WriteString(pw, strings.Repeat("x", 3<<20)+"\n"+ev("pass", "A"))
		_ = pw.Close()
	}()
	res := make(chan []string, 1)
	go func() { res <- verdict(pr, io.Discard, []string{"A"}) }()
	select {
	case got := <-res:
		if len(got) == 0 || !strings.HasPrefix(got[0], "reading go test output:") {
			t.Fatalf("verdict = %q, want a reading error first", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("verdict did not drain its input")
	}
	select {
	case <-wrote:
	case <-time.After(20 * time.Second):
		_ = pr.Close() // unblock the writer goroutine before failing
		t.Fatal("the writer is still blocked: verdict stopped reading")
	}
}

func TestRunPatternAnchored(t *testing.T) {
	if got, want := runPattern([]string{"A", "A/x", "B.c"}), `^(A|B\.c)$`; got != want {
		t.Fatalf("runPattern = %q, want %q", got, want)
	}
}

func TestParseSpecs(t *testing.T) {
	got, err := parseSpecs([]string{"./odb=T,T/sub"})
	if err != nil || !reflect.DeepEqual(got, []spec{{"./odb", []string{"T", "T/sub"}}}) {
		t.Fatalf("parseSpecs = %v, %v", got, err)
	}
	for _, bad := range []string{"x", "=T", "p=", "p=T,", "p=/x", "-flag=T"} {
		if _, err := parseSpecs([]string{bad}); err == nil {
			t.Errorf("parseSpecs(%q) accepted", bad)
		}
	}
}

// Real go test runs of the testdata packages (explicit paths, so ./... never
// builds them): each is red through exactly the refusal it exercises.
func TestRunRedCases(t *testing.T) {
	for _, c := range []struct {
		name, spec, line string
		only             bool // stderr holds no other RED line
	}{
		// Every test passes, the binary exits 1: only the exit status is red.
		{"exit status", "./testdata/exit1=TestOK", "go test exited with an error: exit status 1", true},
		// Forged "--- PASS" after a real skip must not turn the skip green.
		{"forged pass after skip", "./testdata/forge=TestSkipped", "TestSkipped: 2 terminal events, want 1", false},
		// One package of a multi-package pattern skips.
		{"multi-package skip", "./testdata/multi/...=TestX", "TestX: skip, want pass", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errb strings.Builder
			code := run([]string{"--", c.spec}, &out, &errb)
			if code != 1 || !strings.Contains(errb.String(), "RED") || !strings.Contains(errb.String(), c.line) {
				t.Fatalf("code %d, want 1 with %q\nstdout %s\nstderr %s", code, c.line, out.String(), errb.String())
			}
			if c.only && strings.Count(errb.String(), "RED") != 1 {
				t.Fatalf("more than the exit status is red:\n%s", errb.String())
			}
		})
	}
}

// A real go test run of this package: the verdict goes green for tests that
// pass and red (exit 1) for a name that does not exist.
func TestRunEndToEnd(t *testing.T) {
	var out, errb strings.Builder
	if code := run([]string{"--", ".=TestRunPatternAnchored"}, &out, &errb); code != 0 {
		t.Fatalf("green: code %d\n%s%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	code := run([]string{"--", ".=TestNoSuchTest"}, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "TestNoSuchTest: missing") {
		t.Fatalf("red: code %d, stderr %q", code, errb.String())
	}
	if run([]string{"x=T"}, io.Discard, io.Discard) != 2 {
		t.Fatal("missing -- accepted")
	}
	errb.Reset()
	if code := run([]string{"--", "no-equals"}, io.Discard, &errb); code != 2 || !strings.Contains(errb.String(), "bad spec") {
		t.Fatalf("bad spec: code %d, stderr %q", code, errb.String())
	}
}
