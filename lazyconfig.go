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
// repository's configuration could make git run a program, so no git process
// is started for it.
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
// configuration names a promisor remote (remote.<name>.promisor), a partial
// clone (extensions.partialClone) or a remote helper (remote.<name>.vcs).
//
// This is the primary layer, and it holds on every git version. Before git 2.45
// GIT_NO_LAZY_FETCH is not read, and GIT_ALLOW_PROTOCOL does not constrain a
// helper that remote.<name>.vcs names: git takes the name from the config
// verbatim and starts it as a git sub-command (remote.c, transport-helper.c),
// while the allow list is an exact match on a transport name. So a command
// that merely lists refs could start a program the repository's config names.
//
// Scanned: <common>/config, <gitdir>/config.worktree and
// <common>/config.worktree. Section and key match case-insensitively, the
// subsection exactly, as git does. An include or includeIf directive is not
// followed, so a file holding one is refused rather than trusted. A file that
// is missing is skipped; one that cannot be read, is not a regular file, is
// over 1 MiB or does not parse is refused.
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
	for _, e := range cfg.Entries {
		switch {
		case e.Section == "remote" && e.HasSubsection && e.Key == "vcs":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a remote helper is named"}
		case e.Section == "remote" && e.HasSubsection && e.Key == "promisor":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a promisor remote is named"}
		case e.Section == "extensions" && !e.HasSubsection && e.Key == "partialclone":
			return &ConfigError{File: p, Line: e.Line, Name: e.Name(), Reason: "a partial clone is configured"}
		}
	}
	return nil
}
