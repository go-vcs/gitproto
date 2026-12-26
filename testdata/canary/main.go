//go:build unix

// Command canary is the program hostile repositories name in noexec_unix_test.go.
// Running it leaves "<its own path>.ran" behind. Named "gitlog" it is instead a
// recorder: it appends its first argument to "<path>.log" and becomes the git
// named in "<path>.real".
package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	if filepath.Base(exe) != "gitlog" {
		_ = os.WriteFile(exe+".ran", []byte(strings.Join(os.Args, " ")), 0o644)
		return
	}
	git, err := os.ReadFile(exe + ".real")
	if err != nil || len(os.Args) < 2 {
		os.Exit(3)
	}
	f, err := os.OpenFile(exe+".log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		os.Exit(3)
	}
	_, _ = f.WriteString(os.Args[1] + "\n")
	_ = f.Close()
	_ = syscall.Exec(string(git), os.Args, os.Environ())
	os.Exit(3)
}
