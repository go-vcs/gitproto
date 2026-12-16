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
//
// Results are keyed by (package, test). A test must report exactly one
// terminal event: a second one (a later "pass" after a "skip") is red, and a
// non-pass is never overridden. A wanted test is required in EVERY package
// the stream carries. Limit: a forged framework line for a test that never ran
// is indistinguishable from a real event in the stream, so it cannot be caught
// here.
func verdict(r io.Reader, out io.Writer, want []string) []string {
	type key struct{ pkg, test string }
	type result struct {
		action string // first non-pass action, else "pass"
		n      int    // terminal events seen
	}
	got := map[key]*result{}
	pkgs := map[string]bool{}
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
		if e.Package != "" {
			pkgs[e.Package] = true
		}
		if e.Test == "" {
			continue
		}
		switch e.Action {
		case "pass", "fail", "skip":
			k := key{e.Package, e.Test}
			if r := got[k]; r == nil {
				got[k] = &result{e.Action, 1}
			} else {
				r.n++
				if r.action == "pass" {
					r.action = e.Action
				}
			}
		}
	}
	var bad []string
	if err := sc.Err(); err != nil {
		bad = append(bad, "reading go test output: "+err.Error())
		// Keep draining: a reader that stops would block go test's writer.
		_, _ = io.Copy(io.Discard, r)
	}
	if len(pkgs) == 0 {
		pkgs[""] = true // nothing was reported: every wanted test is missing
	}
	label := func(pkg, name string) string {
		if len(pkgs) > 1 {
			return pkg + " " + name
		}
		return name
	}
	pkgList := make([]string, 0, len(pkgs))
	for p := range pkgs {
		pkgList = append(pkgList, p)
	}
	sort.Strings(pkgList)
	wanted := map[string]bool{}
	for _, w := range want {
		wanted[w] = true
		for _, p := range pkgList {
			switch r := got[key{p, w}]; {
			case r == nil:
				bad = append(bad, label(p, w)+": missing (did not run)")
			case r.n > 1:
				bad = append(bad, fmt.Sprintf("%s: %d terminal events, want 1", label(p, w), r.n))
			case r.action != "pass":
				bad = append(bad, label(p, w)+": "+r.action+", want pass")
			}
		}
	}
	var extra []string
	for k, r := range got {
		if !wanted[k.test] && (r.action != "pass" || r.n > 1) {
			extra = append(extra, label(k.pkg, k.test)+": "+r.action+" (not in the expected list)")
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
		if !ok || pkg == "" || list == "" || strings.HasPrefix(pkg, "-") {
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
		// Streamed through an in-process io.Pipe, so output is printed live
		// (a step cancelled during a hang still shows it) and nothing is
		// buffered: memory is bounded by the 1 MiB line cap and the set of
		// test names.
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		done := make(chan []string, 1)
		go func() { done <- verdict(pr, stdout, s.want) }()
		// A go that cannot start is reported like any other go test error,
		// and every expected test is then "missing": red either way.
		runErr := cmd.Run()
		_ = pw.Close()
		bad := <-done
		if runErr != nil {
			bad = append(bad, "go test exited with an error: "+runErr.Error())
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
