package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// platform is the part of the ownership check that differs per OS: who owns a
// file and who the current user is. Tests inject their own, so both outcomes
// of the decision are covered on every OS.
type platform struct {
	// owner returns the identity that owns the OPENED file f (fi is its
	// fstat): a decimal uid on Unix, a SID string on Windows. It is asked about
	// the handle, never about a path that could be swapped after the open. An
	// empty identity is refused by the caller.
	owner func(f *os.File, fi fs.FileInfo) (string, error)
	// self returns the identities that count as the current user: the
	// effective uid on Unix; on Windows the token's user SID, plus the
	// Administrators group SID when the process is elevated and a member of it
	// (the nuance Git for Windows documents for safe.directory).
	self func() ([]string, error)
}

// ownershipCheck is CVE-2022-24765's defence (git-config(1) safe.directory):
// path must be owned by the current user, by a trusted uid, or be listed in
// SafeDirectories. extra are further paths whose listing also vouches for
// path (the work tree that owns a ".git" directory).
func ownershipCheck(p platform, o *Options, path string, f *os.File, fi fs.FileInfo, extra ...string) error {
	if o.SkipOwnership {
		return nil
	}
	if safeListed(o.SafeDirectories, path) {
		return nil
	}
	if filepath.Base(path) == ".git" && safeListed(o.SafeDirectories, filepath.Dir(path)) {
		return nil
	}
	for _, e := range extra {
		if e != "" && safeListed(o.SafeDirectories, e) {
			return nil
		}
	}
	self, selfErr := p.self()
	accepted := append([]string(nil), self...)
	if runtime.GOOS != "windows" {
		for _, u := range o.TrustedUIDs {
			accepted = append(accepted, strconv.FormatUint(uint64(u), 10))
		}
	}
	want := strings.Join(accepted, ",")
	owner, err := p.owner(f, fi)
	if err == nil && owner == "" {
		err = errors.New("the owner is empty")
	}
	if err != nil {
		return &UnsafeError{Path: path, Owner: "unknown", Want: want, Err: err}
	}
	if trustedOwner(owner, accepted) {
		return nil
	}
	return &UnsafeError{Path: path, Owner: owner, Want: want, Err: selfErr}
}

// trustedOwner is the decision: the owner is one of the accepted identities.
func trustedOwner(owner string, accepted []string) bool {
	for _, a := range accepted {
		if owner == a || (isWindows && strings.EqualFold(owner, a)) {
			return true
		}
	}
	return false
}

var isWindows = runtime.GOOS == "windows"

// safeListed implements the safe.directory value syntax: "*", "<dir>" and
// "<dir>/*" (every directory beneath <dir>, however deep, <dir> itself not).
func safeListed(list []string, path string) bool {
	path = normPath(path)
	for _, e := range list {
		if e == "" {
			continue
		}
		if e == "*" {
			return true
		}
		// git compares forward-slash text; on Windows an entry may use either
		// separator, and a rooted path without a drive ("/a", "\a") is absolute
		// for git (is_absolute_path), though not for filepath.IsAbs.
		e = filepath.ToSlash(e)
		if dir, ok := strings.CutSuffix(e, "/*"); ok {
			if dir == "" {
				dir = "/"
			}
			if !rooted(dir) {
				continue
			}
			d := normPath(dir)
			if d != path && strings.HasPrefix(path, strings.TrimSuffix(d, "/")+"/") {
				return true
			}
			continue
		}
		if !rooted(e) {
			continue
		}
		if normPath(e) == path {
			return true
		}
	}
	return false
}

// rooted reports whether a slash-separated safe.directory entry is absolute.
func rooted(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}

func normPath(p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	if isWindows {
		p = strings.ToLower(p)
	}
	return p
}
