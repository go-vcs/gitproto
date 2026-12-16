// Command lanecheck runs `go test -json` for a set of expected tests and
// gives a per-test verdict: every expected test AND subtest must report
// "pass", and no other test of the run may skip or fail. A missing,
// skipped or failed test turns the lane red and the message names it.
//
// It exists for the wasip1 (wazero) CI lane, where a t.Skip (for example
// "GITPROTO_WASI_FIFO not set") still prints a parent "--- PASS" and so
// satisfied the old aggregate `grep -c` count. go test's own exit status is
// not masked: the verdict fails when go test does. It is under internal/ci
// because it is CI plumbing of this module only, not a reusable fleet tool;
// the fleet's gotest checks that each -run alternative matched, but reads no
// per-test outcome, so it cannot tell pass from skip.
//
// Usage: lanecheck [go test flags before --] -- import/path=Test[,Test/sub...] ...
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

// event is the subset of the cmd/test2json schema this program reads.
type event struct {
	Action  string
	Package string
	Test    string
	Output  string
}

// verdict reads test2json events and returns one problem per wanted test
// that did not pass, plus one per unexpected test that skipped or failed.
// Non-JSON lines (build output) are echoed to out and otherwise ignored:
// go test's exit status covers a build failure.
func verdict(r io.Reader, out io.Writer, want []string) []string {
	got := map[string]string{} // test name -> last terminal action
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			fmt.Fprintln(out, sc.Text())
			continue
		}
		if e.Action == "output" {
			fmt.Fprint(out, e.Output)
			continue
		}
		if e.Test == "" {
			continue
		}
		switch e.Action {
		case "pass", "fail", "skip":
			got[e.Test] = e.Action
		}
	}
	var bad []string
	if err := sc.Err(); err != nil {
		bad = append(bad, "reading go test output: "+err.Error())
	}
	wanted := map[string]bool{}
	for _, w := range want {
		wanted[w] = true
		switch a, ok := got[w]; {
		case !ok:
			bad = append(bad, w+": missing (did not run)")
		case a != "pass":
			bad = append(bad, w+": "+a+", want pass")
		}
	}
	var extra []string
	for name, a := range got {
		if !wanted[name] && a != "pass" {
			extra = append(extra, name+": "+a+" (not in the expected list)")
		}
	}
	sort.Strings(extra)
	return append(bad, extra...)
}

// spec is one package and the tests expected from it.
type spec struct {
	pkg  string
	want []string
}

// parseSpecs reads "import/path=Test,Test/sub" arguments.
func parseSpecs(args []string) ([]spec, error) {
	var specs []spec
	for _, a := range args {
		pkg, list, ok := strings.Cut(a, "=")
		if !ok || pkg == "" || list == "" {
			return nil, fmt.Errorf("bad spec %q, want import/path=Test[,Test/sub...]", a)
		}
		s := spec{pkg: pkg}
		for _, n := range strings.Split(list, ",") {
			if n == "" || strings.HasPrefix(n, "/") || strings.HasSuffix(n, "/") {
				return nil, fmt.Errorf("bad test name %q in %q", n, a)
			}
			s.want = append(s.want, n)
		}
		specs = append(specs, s)
	}
	return specs, nil
}

// runPattern anchors every top-level name: `^(A|B)$`. Subtests of those
// run too, and are judged by verdict.
func runPattern(want []string) string {
	seen := map[string]bool{}
	var tops []string
	for _, w := range want {
		top, _, _ := strings.Cut(w, "/")
		if !seen[top] {
			seen[top] = true
			tops = append(tops, regexp.QuoteMeta(top))
		}
	}
	return "^(" + strings.Join(tops, "|") + ")$"
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	var flags, rest []string
	for i, a := range args {
		if a == "--" {
			flags, rest = args[:i], args[i+1:]
			break
		}
	}
	if rest == nil {
		fmt.Fprintln(stderr, "lanecheck: usage: lanecheck [go test flags] -- import/path=Test[,Test/sub] ...")
		return 2
	}
	specs, err := parseSpecs(rest)
	if err != nil {
		fmt.Fprintln(stderr, "lanecheck:", err)
		return 2
	}
	red := false
	for _, s := range specs {
		argv := append([]string{"test", "-json", "-count=1"}, flags...)
		argv = append(argv, "-run", runPattern(s.want), s.pkg)
		cmd := exec.Command("go", argv...)
		cmd.Stderr = stderr
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			fmt.Fprintln(stderr, "lanecheck:", err)
			return 2
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(stderr, "lanecheck:", err)
			return 2
		}
		bad := verdict(pipe, stdout, s.want)
		if err := cmd.Wait(); err != nil {
			bad = append(bad, "go test exited with an error: "+err.Error())
		}
		for _, b := range bad {
			fmt.Fprintf(stderr, "lanecheck: RED %s: %s\n", s.pkg, b)
		}
		if len(bad) > 0 {
			red = true
		} else {
			fmt.Fprintf(stdout, "lanecheck: %s: %d expected test(s) passed\n", s.pkg, len(s.want))
		}
	}
	if red {
		return 1
	}
	return 0
}
