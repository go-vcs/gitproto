package gitproto

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/go-vcs/gitproto/internal/gitconfig"
)

// ErrConfigRefused is matched (errors.Is) by every refusal of checkConfig: the
// repository's configuration could make git run a program, or it names an object
// format other than sha1, so no git process is started for it.
var ErrConfigRefused = errors.New("gitproto: repository configuration refused")

// ConfigError says which configuration file and entry caused a refusal.
type ConfigError struct {
	File   string // the configuration file
	Line   int    // 1-based line of the entry, 0 when none applies
	Name   string // the offending name, e.g. remote.x.vcs; empty for a read failure
	Reason string
	Err    error // the read or parse failure, if any
}

func (e *ConfigError) Error() string {
	where := e.File
	if e.Line > 0 {
		where = fmt.Sprintf("%s:%d", e.File, e.Line)
	}
	if e.Name != "" {
		return fmt.Sprintf("gitproto: refusing repository: %s: %s (%s)", where, e.Reason, e.Name)
	}
	if e.Err != nil {
		return fmt.Sprintf("gitproto: refusing repository: %s: %s: %v", where, e.Reason, e.Err)
	}
	return fmt.Sprintf("gitproto: refusing repository: %s: %s", where, e.Reason)
}

func (e *ConfigError) Unwrap() []error {
	if e.Err != nil {
		return []error{ErrConfigRefused, e.Err}
	}
	return []error{ErrConfigRefused}
}

// maxScanConfigBytes bounds each configuration file read by checkConfig. It is
// larger than the native reader's bound (1 MiB) because a config over that one
// is served through git, and this is the check in front of that git; a file
// over this bound is refused. A variable so that a test can lower it.
var maxScanConfigBytes int64 = 16 << 20

// checkConfig refuses, before any git process is started, a repository whose
// configuration names a promisor remote (remote.<name>.promisor or
// remote.<name>.partialclonefilter), a partial clone (extensions.partialclone,
// core.partialclonefilter) or a remote helper (remote.<name>.vcs).
//
// This is the primary layer, and it holds on every git version. Before git 2.45
// GIT_NO_LAZY_FETCH is not read, and GIT_ALLOW_PROTOCOL does not constrain a
// helper that remote.<name>.vcs names: git takes the name from the config
// verbatim and starts it as a git sub-command (remote.c, transport-helper.c),
// while the allow list is an exact match on a transport name. So a command
// that merely lists refs could start a program the repository's config names.
//
// It also refuses an extensions.objectFormat other than sha1. Every id this
// package accepts has 40 hex digits (ValidOID). In a SHA-256 repository git takes
// one for an abbreviated id, and answers "missing", not an error, when no object
// has that prefix: without the refusal CommonCommits reports that nothing is in
// common. Every objectFormat entry must be sha1, in any scanned file and whatever
// core.repositoryFormatVersion says. That is stricter than git, which keeps the
// last entry of <common>/config and ignores the key when no version is set.
// Package repo also wants every entry to be sha1, but in <common>/config only.
//
// Scanned: <common>/config, <gitdir>/config.worktree and
// <common>/config.worktree. Section and key match case-insensitively, the
// subsection exactly, as git does. An include or includeIf directive is not
// followed, so a file holding one is refused rather than trusted. A file that
// is missing is skipped; one that cannot be read, is not a regular file, is
// over maxScanConfigBytes (16 MiB) or does not parse is refused.
//
// The check reads the configuration before git does: a repository rewritten
// between the two reads is outside what it guarantees (the window is one
// process start); GIT_NO_LAZY_FETCH and GIT_ALLOW_PROTOCOL stay as defence in
// depth.
func (g *GitRepo) checkConfig() error {
	gitdir, common := g.Dir, g.Dir
	if g.Repo != nil {
		if g.Repo.GitDir != "" {
			gitdir = g.Repo.GitDir
		}
		common = gitdir
		if g.Repo.CommonDir != "" {
			common = g.Repo.CommonDir
		}
	} else if _, err := os.Lstat(filepath.Join(g.Dir, "commondir")); err == nil {
		c, err := readCommonDir(g.Dir)
		if err != nil {
			return &ConfigError{File: filepath.Join(g.Dir, "commondir"), Reason: "cannot resolve the common directory", Err: err}
		}
		common = c
	}
	files := []string{
		filepath.Join(common, "config"),
		filepath.Join(gitdir, "config.worktree"),
	}
	if common != gitdir {
		files = append(files, filepath.Join(common, "config.worktree"))
	}
	for _, p := range files {
		if err := scanConfig(p); err != nil {
			return err
		}
	}
	return nil
}

func scanConfig(p string) error {
	max := maxScanConfigBytes
	f, err := openRegular(p, max)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &ConfigError{File: p, Reason: "cannot read configuration", Err: err}
	}
	defer f.Close()
	b, err := readAllFn(io.LimitReader(f, max+1))
	if err != nil {
		return &ConfigError{File: p, Reason: "cannot read configuration", Err: err}
	}
	if int64(len(b)) > max {
		return &ConfigError{File: p, Reason: "configuration too large", Err: errTooLarge}
	}
	cfg, err := gitconfig.ParseBytes(b, gitconfig.Limits{MaxBytes: max, MaxEntries: 1 << 20})
	if err != nil {
		return &ConfigError{File: p, Reason: "cannot parse configuration", Err: err}
	}
	if len(cfg.Includes) > 0 {
		in := cfg.Includes[0]
		return &ConfigError{File: p, Line: in.Line, Name: in.Name(), Reason: "include directives are not followed"}
	}
	// Every key below but extensions.objectformat is one git reads to make a
	// repository a promisor or a partial clone (read at the tags named, in the git
	// source tree):
	//
	//	extensions.partialclone         v2.20.0 setup.c:436, v2.44.0 setup.c:560
	//	                                (names the promisor remote; sha1-file.c:1312 at
	//	                                v2.20.0 fetches a missing object from it)
	//	remote.<name>.promisor          v2.24.0 promisor-remote.c:117, v2.44.0 :115
	//	remote.<name>.partialclonefilter v2.24.0 promisor-remote.c:131, v2.27.0 :128,
	//	                                v2.36.0 :123, v2.44.0 :129 (creates the
	//	                                promisor remote by itself, without promisor)
	//	core.partialclonefilter         v2.20.0 config.c:1347, v2.24.0
	//	                                promisor-remote.c:110, v2.27.0 :107; no longer
	//	                                read at v2.36.0
	//
	// core.partialclonefilter only sets a default filter and does not by itself
	// make a promisor remote; it is refused all the same, as one of the keys that
	// mark a partial clone. remote.<name>.vcs is the other route, a helper git
	// starts by name. The v2.20.0 messages that say "core.partialClone"
	// (builtin/fetch.c:1481) are text: the key git reads is extensions.partialclone.
	for _, e := range cfg.Entries {
		switch {
		case e.Section == "remote" && e.HasSubsection && e.Key == "vcs":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a remote helper is named"}
		case e.Section == "remote" && e.HasSubsection && e.Key == "promisor":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a promisor remote is named"}
		case e.Section == "remote" && e.HasSubsection && e.Key == "partialclonefilter":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a partial clone filter names a promisor remote"}
		case e.Section == "core" && !e.HasSubsection && e.Key == "partialclonefilter":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a partial clone filter is configured"}
		case e.Section == "extensions" && !e.HasSubsection && e.Key == "partialclone":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a partial clone is configured"}
		case e.Section == "extensions" && !e.HasSubsection && e.Key == "objectformat" && e.Value != "sha1":
			// Compared exactly, as git's hash_algo_by_name does (hash.c, v2.98.0
			// :331, a strcmp). A key without a value has Value "" and is refused:
			// git refuses it too (setup.c, handle_extension).
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "the object format is not sha1"}
		}
	}
	return nil
}
