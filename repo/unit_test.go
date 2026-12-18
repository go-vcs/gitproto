package repo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-vcs/gitproto/odb"
	"github.com/go-vcs/gitproto/packfile"
)

func defaultOdbLimits() odb.Limits { return odb.Limits{} }

// minimal builds the smallest directory Open accepts.
func minimal(t *testing.T) string {
	t.Helper()
	d := filepath.Join(real(t, t.TempDir()), "r.git")
	write(t, filepath.Join(d, "HEAD"), "ref: refs/heads/main\n")
	for _, s := range []string{"refs", "objects"} {
		if err := os.MkdirAll(filepath.Join(d, s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestTrustedOwner(t *testing.T) {
	if !trustedOwner("1000", []string{"0", "1000"}) || trustedOwner("1001", []string{"0", "1000"}) || trustedOwner("1", nil) {
		t.Fatal("trustedOwner")
	}
	defer func(v bool) { isWindows = v }(isWindows)
	isWindows = true
	if !trustedOwner("S-1-5-ABC", []string{"s-1-5-abc"}) {
		t.Fatal("SIDs compare case-insensitively on Windows")
	}
	isWindows = false
	if trustedOwner("S-1-5-ABC", []string{"s-1-5-abc"}) {
		t.Fatal("uids compare exactly")
	}
}

// volumeRoot is "/" on unix and the current drive's root ("C:\") on Windows:
// an opened path always carries its volume there.
func volumeRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestSafeListed(t *testing.T) {
	root := volumeRoot(t)
	abs := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	for _, tc := range []struct {
		list []string
		path string
		want bool
	}{
		{nil, abs("a/b"), false},
		{[]string{"*"}, abs("a/b"), true},
		{[]string{abs("a/b")}, abs("a/b"), true},
		{[]string{abs("a/b")}, abs("a/b/c"), false},
		{[]string{abs("a/b") + "/"}, abs("a/b"), true},
		{[]string{abs("a") + "/*"}, abs("a/b/c"), true},
		{[]string{abs("a") + "/*"}, abs("a"), false},
		{[]string{abs("a") + "/*"}, abs("ab/c"), false},
		{[]string{"/*"}, abs("a"), true},
		{[]string{"a/b"}, abs("a/b"), false},
		{[]string{"a/*"}, abs("a/b"), false},
		{[]string{"", abs("x")}, abs("a"), false},
	} {
		if got := safeListed(tc.list, tc.path); got != tc.want {
			t.Errorf("safeListed(%q, %q) = %v", tc.list, tc.path, got)
		}
	}
}

// On Windows a drive-less rooted entry is anchored to the current drive, as
// git's real_pathdup does, so "/*" does not cover a UNC path and "/a" matches
// the drive path. anchorDrive stands in for GetFullPathName on any platform.
func TestSafeListedAnchorsDriveLessEntries(t *testing.T) {
	defer func(v bool, f func(string) (string, error)) { isWindows, anchorDrive = v, f }(isWindows, anchorDrive)
	isWindows = true
	// vol stands for the current drive; it must be absolute on the host, as
	// GetFullPathName's result is, or absEntry refuses it.
	vol := filepath.Join(volumeRoot(t), "vol")
	anchorDrive = func(p string) (string, error) { return vol + p, nil }
	in := func(p string) string { return filepath.Join(vol, filepath.FromSlash(p)) }
	for _, tc := range []struct {
		list []string
		path string
		want bool
	}{
		{[]string{"/*"}, "//server/share/x", false},
		{[]string{"/*"}, in("a"), true},
		{[]string{"/a/b"}, in("a/b"), true},
		{[]string{"/a/b"}, "/a/b", false},
		{[]string{"/a/*"}, in("a/b"), true},
		{[]string{"/a/*"}, "/a/b", false},
		{[]string{"//server/share"}, "//server/share", true},
		{[]string{"//server/share/*"}, "//server/share/x", true},
		// An incomplete UNC volume would prefix every UNC or device path.
		{[]string{"///*"}, "//server/share/x", false},
		{[]string{`\\\*`}, "//server/share/x", false},
		{[]string{"//server/*"}, "//server/share/x", false},
		{[]string{"//./*"}, "//./pipe/x", false},
		{[]string{"//"}, "//", false},
		// The device namespace is refused as a whole.
		{[]string{"//?/UNC/*"}, "//?/UNC/server/share/x", false},
		{[]string{"//./unc/*"}, "//./UNC/server/share/x", false},
		{[]string{"//?/GLOBALROOT/*"}, "//?/GLOBALROOT/Device/x", false},
		{[]string{"//?/C:/a"}, "//?/C:/a", false},
	} {
		if got := safeListed(tc.list, tc.path); got != tc.want {
			t.Errorf("safeListed(%q, %q) = %v", tc.list, tc.path, got)
		}
	}
	// An anchor that fails, or does not come back absolute, vouches for nothing.
	anchorDrive = func(string) (string, error) { return "", errors.New("boom") }
	if safeListed([]string{"/*"}, in("a")) {
		t.Error("failed anchor vouched")
	}
	anchorDrive = func(p string) (string, error) { return "rel" + p, nil }
	if safeListed([]string{"/a"}, "rel/a") {
		t.Error("relative anchor vouched")
	}
}

// A refused entry must not fall through to the comparison: its empty
// stand-in cleans to ".", which would then match the path ".".
func TestSafeListedRefusedEntryVouchesForNothing(t *testing.T) {
	for _, e := range []string{"rel", "./rel", "rel/*", "./*"} {
		for _, p := range []string{".", "rel", "x"} {
			if safeListed([]string{e}, p) {
				t.Errorf("safeListed(%q, %q) vouched for a relative entry", e, p)
			}
		}
	}
}

func TestOwnershipCheck(t *testing.T) {
	root := volumeRoot(t)
	p := filepath.Join(root, "x", "r")
	plat := func(owner string, oerr error, self ...string) platform {
		return platform{
			owner: func(*os.File, fs.FileInfo) (string, error) { return owner, oerr },
			self:  func() ([]string, error) { return self, nil },
		}
	}
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		plat platform
		o    Options
		path string
		ok   bool
	}{
		{"own", plat("1000", nil, "1000"), Options{}, p, true},
		{"other", plat("1", nil, "1000"), Options{}, p, false},
		{"admin-owned, elevated", plat("S-1-5-32-544", nil, "S-1-5-21-1", "S-1-5-32-544"), Options{}, p, true},
		{"admin-owned, not elevated", plat("S-1-5-32-544", nil, "S-1-5-21-1"), Options{}, p, false},
		{"trusted uid", plat("0", nil, "1000"), Options{TrustedUIDs: []uint32{0}}, p, runtimeUnix()},
		{"listed", plat("1", nil, "1000"), Options{SafeDirectories: []string{p}}, p, true},
		{".git vouched by its work tree entry", plat("1", nil, "1000"), Options{SafeDirectories: []string{filepath.Join(root, "x")}}, filepath.Join(root, "x", ".git"), true},
		{"not .git, parent listed", plat("1", nil, "1000"), Options{SafeDirectories: []string{filepath.Join(root, "x")}}, p, false},
		{"skip", plat("1", nil, "1000"), Options{SkipOwnership: true}, p, true},
		{"owner error", plat("", boom, "1000"), Options{}, p, false},
		// An empty identity (an unresolvable SID) must not match an empty
		// "self" either.
		{"empty owner", plat("", nil, "1000"), Options{}, p, false},
		{"empty owner, empty self", plat("", nil, ""), Options{}, p, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ownershipCheck(tc.plat, &tc.o, tc.path, nil, nil)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				var u *UnsafeError
				if !errors.Is(err, ErrUnsafe) || !errors.As(err, &u) || u.Path != tc.path {
					t.Fatalf("%#v", err)
				}
				if err.Error() == "" {
					t.Fatal("empty message")
				}
			}
		})
	}
	// extra: the explicit work tree vouches.
	o := Options{SafeDirectories: []string{filepath.Join(root, "w")}}
	if err := ownershipCheck(plat("1", nil, "1000"), &o, p, nil, nil, filepath.Join(root, "w")); err != nil {
		t.Fatal(err)
	}
}

func runtimeUnix() bool { return !isWindows }

// A foreign-owned repository is refused through Open, by injection (the files
// are ours, the injected owner is not), and listing it lets it through.
func TestOpenRefusesForeignOwner(t *testing.T) {
	d := minimal(t)
	foreign := platform{
		owner: func(*os.File, fs.FileInfo) (string, error) { return "4242", nil },
		self:  func() ([]string, error) { return []string{strconv.Itoa(os.Geteuid())}, nil },
	}
	if r, err := open(d, Options{}, foreign); !errors.Is(err, ErrUnsafe) {
		if r != nil {
			r.Close()
		}
		t.Fatalf("got %v", err)
	}
	r, err := open(d, Options{SafeDirectories: []string{d}}, foreign)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	r, err = open(d, Options{TrustedUIDs: []uint32{4242}}, foreign)
	if runtimeUnix() != (err == nil) {
		t.Fatalf("trusted uid: %v", err)
	}
	if r != nil {
		r.Close()
	}
}

func TestWindowsHostile(t *testing.T) {
	for p, want := range map[string]bool{
		`\\host\share`: true, `//host/share`: true, `\\?\C:\x`: true, `\\.\dev`: true, `\??\C:`: true,
		`C:x`: true, `c:`: true, `C:\x`: false, `C:/x`: false, `rel\x`: false, `/abs`: false, ``: false, `x:`: true,
	} {
		if got := windowsHostile(p); got != want {
			t.Errorf("windowsHostile(%q) = %v", p, got)
		}
	}
	c := &opener{o: &Options{}}
	defer func(v bool) { isWindows = v }(isWindows)
	isWindows = true
	if _, err := c.resolve(`C:\r`, `\\evil\share`); !errors.Is(err, ErrConfined) {
		t.Fatalf("got %v", err)
	}
	// With Confine too: resolving it on disk would contact the host before
	// the root could refuse it (TestResolveHostileUnderConfine).
	c.o.Confine, c.baseDir = `C:\r`, `C:\r`
	if _, err := c.resolve(`C:\r`, `\\evil\share`); !errors.Is(err, ErrConfined) {
		t.Fatalf("with Confine: got %v", err)
	}
	c.baseDir = ""
	isWindows = false
	c.o.Confine = ""
	if _, err := c.resolve("/r", `\\evil\share`); err != nil {
		t.Fatal(err)
	}
}

func TestPathTable(t *testing.T) {
	r := &Repository{GitDir: "/g/wt", CommonDir: "/g/main", ObjectsDir: "/alt/objects"}
	for n, want := range map[string]string{
		"HEAD":                 "/g/wt/HEAD",
		"index":                "/g/wt/index",
		"config.worktree":      "/g/wt/config.worktree",
		"logs/HEAD":            "/g/wt/logs/HEAD",
		"info/sparse-checkout": "/g/wt/info/sparse-checkout",
		"refs/bisect/x":        "/g/wt/refs/bisect/x",
		"refs/heads/main":      "/g/main/refs/heads/main",
		"logs/refs/heads/m":    "/g/main/logs/refs/heads/m",
		"logs/refs/worktree/a": "/g/wt/logs/refs/worktree/a",
		"config":               "/g/main/config",
		"packed-refs":          "/g/main/packed-refs",
		"objects":              "/alt/objects",
		"objects/pack/x":       "/alt/objects/pack/x",
		"info/exclude":         "/g/main/info/exclude",
		"hooks/h":              "/g/main/hooks/h",
		"FETCH_HEAD":           "/g/wt/FETCH_HEAD",
		"/HEAD/":               "/g/wt/HEAD",
	} {
		if got := filepath.ToSlash(r.Path(n)); got != want {
			t.Errorf("Path(%q) = %s, want %s", n, got, want)
		}
	}
}

func TestObjectsAndClose(t *testing.T) {
	d := minimal(t)
	r, err := Open(d, Options{SkipOwnership: true})
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.Objects(odb.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	// The minimal repository has no objects/pack: the error is the stat's, not
	// the closed handle's.
	if _, err := r.PackInfo(); err == nil || strings.Contains(err.Error(), "closed Repository") || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PackInfo on an open Repository without objects/pack = %v; want fs.ErrNotExist", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal("Close is idempotent")
	}
	if fi, err := r.PackInfo(); err == nil || !strings.Contains(err.Error(), "closed Repository") {
		t.Fatalf("PackInfo after Close = %v, %v; want a closed-Repository error", fi, err)
	}
	if _, err := r.Objects(odb.Limits{}); err == nil {
		t.Fatal("Objects after Close")
	}
	if !r.Bare || r.FormatVersion != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestConfigWorktree(t *testing.T) {
	d := minimal(t)
	wt := filepath.Join(filepath.Dir(d), "w")
	os.Mkdir(wt, 0o755)
	write(t, filepath.Join(d, "config"), "[core]\n\tworktree = ../w\n\tbare = false\n")
	r, err := Open(d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r.WorkTree != wt || !r.WorkTreeFromConfig || r.Bare {
		t.Fatalf("%+v", r)
	}
	r.Close()
	// An explicit WorkTree wins and does not claim the config chose it.
	other := filepath.Join(filepath.Dir(d), "o")
	os.Mkdir(other, 0o755)
	r, err = Open(d, Options{WorkTree: other})
	if err != nil || r.WorkTree != other || r.WorkTreeFromConfig {
		t.Fatalf("%v %+v", err, r)
	}
	r.Close()
	// worktreeconfig: config.worktree is read, and wins.
	write(t, filepath.Join(d, "config"), "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tworktreeConfig = true\n")
	write(t, filepath.Join(d, "config.worktree"), "[core]\n\tbare = false\n")
	r, err = Open(d, Options{})
	if err != nil || r.Bare {
		t.Fatalf("%v %+v", err, r)
	}
	r.Close()
	// Includes are not followed.
	write(t, filepath.Join(d, "config"), "[include]\n\tpath = /etc/passwd\n")
	if _, err := Open(d, Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestBareDefaultByName(t *testing.T) {
	w := real(t, t.TempDir())
	d := filepath.Join(w, ".git")
	for _, s := range []string{"refs", "objects"} {
		os.MkdirAll(filepath.Join(d, s), 0o755)
	}
	write(t, filepath.Join(d, "HEAD"), "ref: refs/heads/main\n")
	r, err := Open(d, Options{})
	if err != nil || r.Bare {
		t.Fatalf("%v %+v", err, r)
	}
	r.Close()
}

func TestSmallParsers(t *testing.T) {
	for in, ok := range map[string]bool{
		"gitdir: /a\n": true, "gitdir: /a": true, "gitdir: /a \r\n": true, "gitdir:/a": false, "": false,
		"gitdir: \n": false, "gitdir: /a\n/b\n": false, "gitdir: /a\x00": false, "gitdir: /a\rb": false,
	} {
		got, err := parseGitfile([]byte(in))
		if (err == nil) != ok {
			t.Errorf("parseGitfile(%q) = %q, %v", in, got, err)
		}
	}
	// A gitfile loses only its line break (git's read_gitfile_gently): a
	// trailing space is part of the path.
	for in, want := range map[string]string{
		"gitdir: /a \r\n": "/a ", "gitdir: /a\r\n\r\n": "/a", "gitdir: /a\t": "/a\t", "gitdir:  /a": " /a", "gitdir: /a\r": "/a",
	} {
		if got, err := parseGitfile([]byte(in)); err != nil || got != want {
			t.Errorf("parseGitfile(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if s, err := parseCommondir([]byte("../x \n")); err != nil || s != "../x" {
		t.Fatal(s, err)
	}
	for in, ok := range map[string]bool{
		"ref: refs/heads/main\n": true, "ref:refs/heads/main": true, "ref: refs/": false, "ref: heads/x": false,
		"ref: refs/heads/a\x01": false, "0123456789abcdef0123456789abcdef01234567\n": true,
		"0123456789abcdef0123456789abcdef0123456": false, "g123456789abcdef0123456789abcdef01234567": false,
		"ref: refs/a\x00": false, "": false,
		"ref: refs/../../../../etc/passwd": false, "ref: refs/heads/..": false, "ref: refs/./x": false,
		"ref: refs/heads//x": false, "ref: refs/heads/": false, "ref: refs/.hidden": false,
		"ref: refs/heads/a.b": true, `ref: refs/heads/a\b`: false,
	} {
		if validHEAD([]byte(in)) != ok {
			t.Errorf("validHEAD(%q) != %v", in, ok)
		}
	}
}

func TestErrors(t *testing.T) {
	e := fail(ErrUnsupported, "/p", "x %d", 1)
	if !errors.Is(e, ErrUnsupported) || errors.Is(e, ErrUnsafe) || !strings.Contains(e.Error(), "/p") {
		t.Fatal(e)
	}
	w := failWrap(ErrNotRepository, "/p", fs.ErrNotExist)
	if !errors.Is(w, fs.ErrNotExist) || !errors.Is(w, ErrNotRepository) {
		t.Fatal(w)
	}
	l := &Error{Kind: packfile.ErrLimit, Path: "/p"}
	if !errors.Is(l, packfile.ErrLimit) || l.Error() == "" {
		t.Fatal(l)
	}
}

func TestLimitsDefaults(t *testing.T) {
	l := Limits{}.withDefaults()
	if l.MaxSmallFile != 8<<10 || l.MaxConfigBytes != 1<<20 || l.MaxDiscoverConfigBytes != 8<<20 {
		t.Fatalf("%+v", l)
	}
	l = Limits{MaxSmallFile: 5, MaxConfigBytes: 7, MaxDiscoverConfigBytes: candidateCost + 9}.withDefaults()
	if l.MaxSmallFile != 5 || l.MaxConfigBytes != 7 || l.MaxDiscoverConfigBytes != candidateCost+9 {
		t.Fatalf("%+v", l)
	}
}
