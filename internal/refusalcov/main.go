// Command refusalcov reads a Go cover profile and reports which refusal
// branches of a package were never executed: a coverage block whose source
// lines build a refusal (corrupt(, limitErr(, ErrMissingBase) and whose count
// is zero. It is the replay that shows a fuzz corpus reached every refusal.
//
//	go test -coverprofile=c.out ./packfile
//	refusalcov --module github.com/go-vcs/gitproto --dir . c.out
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

var osExit = os.Exit

// Marks identify a refusal in source text.
var Marks = []string{"corrupt(", "limitErr(", "ErrMissingBase", "errors.New(\"packfile:"}

type block struct {
	file       string
	start, end int
	count      int
}

// Report is the verdict over one profile.
type Report struct {
	Refusals int      // blocks holding a refusal
	Hit      int      // of those, executed
	Missed   []string // file:line: source of each block never executed
}

// Analyze reads the profile and the sources under dir (the module path
// prefix of each profile file name is replaced by dir). Only non-test files
// whose path contains onlyDir are considered.
func Analyze(profile io.Reader, module, dir, onlyDir string) (*Report, error) {
	var blocks []block
	sc := bufio.NewScanner(profile)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "mode:") || line == "" {
			continue
		}
		b, err := parseBlock(line)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, b)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("refusalcov: the profile holds no block")
	}
	sources := map[string][]string{}
	rep := &Report{}
	for _, b := range blocks {
		rel, ok := strings.CutPrefix(b.file, module+"/")
		if !ok || !strings.Contains(rel, onlyDir) || strings.HasSuffix(rel, "_test.go") {
			continue
		}
		lines, ok := sources[rel]
		if !ok {
			raw, err := os.ReadFile(filepath.Join(dir, rel))
			if err != nil {
				return nil, err
			}
			lines = strings.Split(string(raw), "\n")
			sources[rel] = lines
		}
		if b.start < 1 || b.end > len(lines) {
			return nil, fmt.Errorf("refusalcov: %s:%d-%d is outside the file", rel, b.start, b.end)
		}
		text := strings.Join(lines[b.start-1:b.end], "\n")
		if !isRefusal(text) {
			continue
		}
		rep.Refusals++
		if b.count > 0 {
			rep.Hit++
			continue
		}
		rep.Missed = append(rep.Missed, fmt.Sprintf("%s:%d: %s", rel, b.start, strings.TrimSpace(lines[b.start-1])))
	}
	return rep, nil
}

func isRefusal(text string) bool {
	for _, m := range Marks {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// parseBlock parses "file:l.c,l.c nstmt count".
func parseBlock(line string) (block, error) {
	bad := fmt.Errorf("refusalcov: malformed profile line %q", line)
	colon := strings.LastIndexByte(line, ':')
	if colon < 0 {
		return block{}, bad
	}
	var b block
	b.file = line[:colon]
	f := strings.Fields(line[colon+1:])
	if len(f) != 3 {
		return block{}, bad
	}
	rng := strings.SplitN(f[0], ",", 2)
	if len(rng) != 2 {
		return block{}, bad
	}
	var err error
	if b.start, err = strconv.Atoi(strings.SplitN(rng[0], ".", 2)[0]); err != nil {
		return block{}, bad
	}
	if b.end, err = strconv.Atoi(strings.SplitN(rng[1], ".", 2)[0]); err != nil {
		return block{}, bad
	}
	if b.count, err = strconv.Atoi(f[2]); err != nil {
		return block{}, bad
	}
	return b, nil
}

// RootCmd builds the command.
func RootCmd() *cobra.Command {
	var module, dir, only string
	cmd := &cobra.Command{
		Use:           "refusalcov [flags] <cover-profile>",
		Short:         "list the refusal branches a cover profile never executed",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer f.Close()
			rep, err := Analyze(f, module, dir, only)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, m := range rep.Missed {
				fmt.Fprintln(out, "MISSED", m)
			}
			fmt.Fprintf(out, "refusal blocks: %d, executed: %d, never executed: %d\n", rep.Refusals, rep.Hit, len(rep.Missed))
			if len(rep.Missed) > 0 {
				return fmt.Errorf("%d refusal block(s) never executed", len(rep.Missed))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&module, "module", "", "module path prefix of the profile's file names")
	cmd.Flags().StringVar(&dir, "dir", ".", "module root on disk")
	cmd.Flags().StringVar(&only, "only", "packfile/", "only files whose module-relative path contains this")
	_ = cmd.MarkFlagRequired("module")
	return cmd
}

func main() {
	if err := RootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		osExit(1)
	}
}
