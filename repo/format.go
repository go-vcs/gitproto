package repo

import (
	"errors"
	"strings"

	"github.com/go-vcs/gitproto/internal/gitconfig"
	"github.com/go-vcs/gitproto/packfile"
)

// parseConfig parses repository config bytes (already bounded) with the
// shared parser. A file with include or includeIf is unsupported: following
// it reads files the repository chooses, and ignoring it could hide
// core.worktree or an extension.
func parseConfig(b []byte, shown string, lim Limits) (*gitconfig.Config, error) {
	cfg, err := gitconfig.ParseBytes(b, gitconfig.Limits{MaxBytes: lim.MaxConfigBytes})
	if err != nil {
		if errors.Is(err, packfile.ErrLimit) {
			return nil, failWrap(packfile.ErrLimit, shown, err)
		}
		return nil, failWrap(ErrUnsupported, shown, err)
	}
	if len(cfg.Includes) > 0 {
		return nil, fail(ErrUnsupported, shown, "include directives are not followed (line %d)", cfg.Includes[0].Line)
	}
	return cfg, nil
}

// format is what the main config says about the repository's format.
type format struct {
	version    int
	extensions map[string]string
}

// v1Only names the extensions git 2.54 refuses under repository format 0.
var v1Only = map[string]bool{
	"noop-v1": true, "objectformat": true, "compatobjectformat": true,
	"refstorage": true, "relativeworktrees": true, "submodulepathconfig": true,
}

// checkFormat validates core.repositoryFormatVersion and extensions.* per
// gitrepository-layout(5) « Git Repository Format Versions » and git-config(1):
// version 0 and 1 are accepted, anything else is not; under version 1 an
// unknown extension is refused; under any version an object format other than
// sha1 is refused.
func checkFormat(cfg *gitconfig.Config, shown string) (format, error) {
	f := format{extensions: map[string]string{}}
	v, set, err := cfg.StrictInt32("core.repositoryformatversion")
	if err != nil {
		return f, failWrap(ErrUnsupported, shown, err)
	}
	if !set {
		v = 0
	}
	if v != 0 && v != 1 {
		return f, fail(ErrUnsupported, shown, "repository format version %d", v)
	}
	f.version = int(v)
	const prefix = "extensions."
	for _, e := range cfg.Section("extensions") {
		name := e.Name()
		key := strings.TrimPrefix(name, prefix)
		f.extensions[key] = e.Value
		// git refuses these under version 0 ("repo version is 0, but v1-only
		// extension found"), whatever their value: the v1_only_extensions
		// list that handle_extension() fills in setup.c, read by
		// check_repository_format_gently(). Verified against git 2.54.0:
		// preciousobjects, partialclone and worktreeconfig are accepted at 0.
		if f.version == 0 && v1Only[key] {
			return f, fail(ErrUnsupported, shown, "repository format version 0 with the version-1 extension %s", name)
		}
		if key == "objectformat" {
			if !e.HasValue || e.Value != "sha1" {
				return f, fail(ErrUnsupported, shown, "object format %q", e.Value)
			}
			continue
		}
		if f.version == 0 {
			continue // git reads only the four « respected regardless » ones
		}
		switch key {
		case "noop", "noop-v1", "preciousobjects", "partialclone":
		case "worktreeconfig", "relativeworktrees", "submodulepathconfig":
			if _, _, err := cfg.StrictBool(name); err != nil {
				return f, failWrap(ErrUnsupported, shown, err)
			}
		case "refstorage":
			if !e.HasValue || e.Value != "files" {
				return f, fail(ErrUnsupported, shown, "ref storage %q", e.Value)
			}
		default: // compatobjectformat, an unknown name, an extension with a subsection
			return f, fail(ErrUnsupported, shown, "extension %s", name)
		}
	}
	return f, nil
}
