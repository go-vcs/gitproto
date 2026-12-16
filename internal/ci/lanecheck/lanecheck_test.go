package main

import (
	"io"
	"reflect"
	"strings"
	"testing"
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
	for _, bad := range []string{"x", "=T", "p=", "p=T,", "p=/x"} {
		if _, err := parseSpecs([]string{bad}); err == nil {
			t.Errorf("parseSpecs(%q) accepted", bad)
		}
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
