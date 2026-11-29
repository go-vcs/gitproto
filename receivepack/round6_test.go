package receivepack

// Round 6 of the security review: a name a folding file system makes a name
// the component rules refuse (the lock file of another ref), default-ignorable
// code points, Windows device names, the Unicode tables of the two libraries.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/go-vcs/gitproto/pktline"
)

// Invisible code points, spelled by their numbers so that they stay visible.
var (
	zwsp = string(rune(0x200b))
	bom  = string(rune(0xfeff))
	shy  = string(rune(0xad))
)

func r6parse(refs ...string) (*Request, error) {
	return Parse(pktline.NewReader(bytes.NewReader(pktCommands(refs))), Limits{})
}

// U+034F in the input, anywhere, is refused by CheckRefName and by Parse.
func TestR6InputCGJRefused(t *testing.T) {
	for _, s := range []string{"a͏b", "͏", "é͏̣", "a/͏/b", "ᾳ͏́", "x͏"} {
		ref := "refs/heads/" + s
		if err := CheckRefName(ref); err == nil {
			t.Errorf("CheckRefName accepted %+q", ref)
		}
		req, err := r6parse(ref)
		var pe *ProtocolError
		if err == nil || !errors.As(err, &pe) || req != nil {
			t.Errorf("Parse(%+q) = %v, %v; want a *ProtocolError", ref, req, err)
		}
	}
}

// The component rules apply to the component as the file system folds it.
func TestR6FoldedComponentRules(t *testing.T) {
	refused := []string{
		"main.LOCK", "main.Lock", "main.locK", "main.locK", // Kelvin sign folds to k
		"main.LOCK/x", "main.lock", "x/main.Lock/y",
		"main." + zwsp + "lock", "main.lock" + zwsp, "main.lock" + shy, zwsp + ".hidden", bom + ".hidden", shy + ".hidden",
		"main.lock./x", "a./b", "é./b", "é.LOCK", "é/.x", "é/x.lOcK/y",
	}
	for _, c := range refused {
		if err := CheckRefName("refs/heads/" + c); err == nil {
			t.Errorf("CheckRefName accepted refs/heads/%+q (key %+q)", c, FoldKey("refs/heads/"+c))
		}
		if _, err := r6parse("refs/heads/" + c); err == nil {
			t.Errorf("Parse accepted refs/heads/%+q", c)
		}
	}
	accepted := []string{"main", "locker", "main.locked", "lock", "é", "é.lockx", "lock.é", "é2", "a.b/c.d"}
	for _, c := range accepted {
		if err := CheckRefName("refs/heads/" + c); err != nil {
			t.Errorf("CheckRefName refused refs/heads/%+q: %v", c, err)
		}
	}
}

// Every default-ignorable range of the table is refused, ends included.
func TestR6DefaultIgnorablesRefused(t *testing.T) {
	var n int
	for _, rg := range defaultIgnorable.R16 {
		for _, r := range []rune{rune(rg.Lo), rune(rg.Hi)} {
			n++
			if CheckRefName("refs/heads/a"+string(r)+"b") == nil {
				t.Errorf("accepted U+%04X", r)
			}
		}
	}
	for _, rg := range defaultIgnorable.R32 {
		for _, r := range []rune{rune(rg.Lo), rune(rg.Hi)} {
			n++
			if CheckRefName("refs/heads/a"+string(r)+"b") == nil {
				t.Errorf("accepted U+%04X", r)
			}
		}
	}
	if n < 30 {
		t.Errorf("only %d code points tried", n)
	}
}

// Windows (git: is_valid_win32_path, compat/mingw.c, core.protectNTFS): device
// names with any extension in any case, the characters " < > |, a component
// that ends with a dot.
func TestR6NTFSNames(t *testing.T) {
	refused := []string{
		"nul", "NUL", "Nul.txt", "con", "CON.x.y", "prn", "aux", "AUX.log", "com1", "COM9.txt", "lpt0", "lpt9", "LPT5.x",
		"conin$", "CONOUT$", "nul .txt", "aux:stream", "x/nul/y", "é/con",
		"a\"b", "a<b", "a>b", "a|b", "a.", "x/a./b",
	}
	for _, c := range refused {
		if err := CheckRefName("refs/heads/" + c); err == nil {
			t.Errorf("CheckRefName accepted refs/heads/%+q", c)
		}
	}
	accepted := []string{"console", "auxiliary", "com0", "com10", "com", "lpt", "lptx", "nulx", "connect", "prnt", "conin", "a.nul", "x.con", "my.aux"}
	for _, c := range accepted {
		if err := CheckRefName("refs/heads/" + c); err != nil {
			t.Errorf("CheckRefName refused refs/heads/%+q: %v", c, err)
		}
	}
}

func TestR6CheckRefNameIsBounded(t *testing.T) {
	long := "refs/heads/" + strings.Repeat("é", maxCheckedRefName)
	t0 := time.Now()
	if err := CheckRefName(long); err == nil {
		t.Error("accepted a name of more than 65520 bytes")
	}
	if d := time.Since(t0); d > time.Second {
		t.Errorf("the refusal took %v", d)
	}
	ok := "refs/heads/" + strings.Repeat("a", maxCheckedRefName-len("refs/heads/"))
	if err := CheckRefName(ok); err != nil {
		t.Errorf("refused a name of exactly the bound: %v", err)
	}
}

func uniVersion(t *testing.T, v string) (n [3]int) {
	t.Helper()
	for i, p := range strings.SplitN(v, ".", 3) {
		x, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("version %q: %v", v, err)
		}
		n[i] = x
	}
	return n
}

// `unassigned` asks package unicode (the toolchain), the fold asks x/text: a
// toolchain whose tables are NEWER than x/text's would call assigned a code
// point the fold cannot fold, and CheckRefName would accept it. The two x/text
// tables must agree with each other, and unicode must not be newer.
func TestR6UnicodeTablesAgree(t *testing.T) {
	t.Logf("unicode %s, norm %s, cases %s", unicode.Version, norm.Version, cases.UnicodeVersion)
	if norm.Version != cases.UnicodeVersion {
		t.Errorf("norm %s and cases %s are not one Unicode version", norm.Version, cases.UnicodeVersion)
	}
	u, x := uniVersion(t, unicode.Version), uniVersion(t, norm.Version)
	for i := range u {
		if u[i] < x[i] {
			return
		}
		if u[i] > x[i] {
			t.Fatalf("the toolchain's Unicode %s is newer than x/text's %s: a code point it assigns would not be folded; bump golang.org/x/text", unicode.Version, norm.Version)
		}
	}
}

// Round 6 repro against the file system: whatever name the file system makes
// the lock file of another is refused, and a leading-dot alias too.
func TestR6OracleLockFileAlias(t *testing.T) {
	dir := fsOracleDir(t)
	cands := []string{"main.LOCK", "main.Lock", "main.locK", "main.​lock", "main.lock​", "main.lock­", "main.locK"}
	for _, c := range cands {
		if _, err := fsPut(dir, c, "ref "+c); err != nil {
			t.Logf("%+q refused by fs: %v", c, err)
			continue
		}
		owner, err := fsPut(dir, "main.lock", "lockfile")
		if err != nil {
			t.Fatal(err)
		}
		if owner != "lockfile" && CheckRefName("refs/heads/"+c) == nil {
			t.Errorf("LOCK ALIAS: refs/heads/%+q is accepted and IS main.lock on this file system", c)
		}
		_ = os.Remove(filepath.Join(dir, c))
		_ = os.Remove(filepath.Join(dir, "main.lock"))
	}
	for _, c := range []string{zwsp + ".hidden", bom + ".hidden", shy + ".hidden"} {
		if _, err := fsPut(dir, ".hidden", "dot"); err != nil {
			t.Fatal(err)
		}
		owner, err := fsPut(dir, c, "x")
		if err == nil && owner == "dot" && CheckRefName("refs/heads/"+c) == nil {
			t.Errorf("DOT ALIAS %+q", c)
		}
		_ = os.Remove(filepath.Join(dir, c))
		_ = os.Remove(filepath.Join(dir, ".hidden"))
	}
}

// The deadline is read exactly twice by a one-command Parse, and an overrun at
// either read is an error with no Request.
func TestR6ParseOverdueIsAnError(t *testing.T) {
	old := clockNow
	defer func() { clockNow = old }()
	for late := 1; late <= 3; late++ {
		calls := 0
		clockNow = func() time.Time {
			calls++
			if calls >= late {
				return time.Now().Add(time.Hour)
			}
			return time.Now()
		}
		req, err := r6parse("refs/heads/é")
		if calls >= late && (err == nil || req != nil) {
			t.Errorf("late success: clock late from read %d", late)
		}
		var pe *ProtocolError
		if err != nil && !errors.As(err, &pe) {
			t.Errorf("not a *ProtocolError: %v", err)
		}
	}
	clockNow = old
	req, err := r6parse("refs/heads/é", "refs/heads/É")
	if err != nil {
		t.Fatal(err)
	}
	clockNow = func() time.Time { return time.Now().Add(time.Hour) }
	a, b, ok, err := req.FoldCollision()
	if err == nil || ok || a != "" || b != "" {
		t.Errorf("FoldCollision after the deadline: %q %q %v %v", a, b, ok, err)
	}
}

// A panic is an assertion too: the guards below sit in front of an index or a
// slice, and a mutant that removes one must fail a test by what it asserts.
func r6NoPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("%s panicked: %v", what, p)
		}
	}()
	f()
}

func TestR6ReservedDeviceNameBoundaries(t *testing.T) {
	for _, c := range []struct {
		comp string
		want bool
	}{
		{"", false}, {"a", false}, {"au", false}, {"co", false}, {"nu", false},
		{"aux", true}, {"com", false}, {"lpt", false}, {"com1", true}, {"lpt0", true},
		{"com0", false}, {"com9", true}, {"lpt9", true}, {"com:", false}, {"lpt:", false},
		{"coma", false}, {"lpta", false}, {"conin", false}, {"conin$", true}, {"conout$", true},
		{"conout", false}, {"con.", true}, {"nul ", true},
	} {
		r6NoPanic(t, strconv.Quote(c.comp), func() {
			if got := reservedDeviceName(c.comp); got != c.want {
				t.Errorf("reservedDeviceName(%q) = %v, want %v", c.comp, got, c.want)
			}
		})
	}
}

func TestR6FoldKeyOfOneAndManyComponents(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"a", "a"}, {"A", "a"}, {"a/b", "a/b"}, {"A/B/C", "a/b/c"},
	} {
		r6NoPanic(t, strconv.Quote(c.in), func() {
			if got := FoldKey(c.in); got != c.want {
				t.Errorf("FoldKey(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestR6FoldKeyNonASCIIComponents(t *testing.T) {
	for _, p := range [][2]string{{"É", "é"}, {"É/x", "é/x"}, {"x/É", "x/é"}, {"x/É/y", "x/é/y"}} {
		r6NoPanic(t, strconv.Quote(p[0]), func() {
			if a, b := FoldKey(p[0]), FoldKey(p[1]); a != b || a == "" {
				t.Errorf("FoldKey(%q) = %q, FoldKey(%q) = %q: not one key", p[0], a, p[1], b)
			}
		})
	}
}

func TestR6FoldCollisionNeedsAParsedRequest(t *testing.T) {
	r6NoPanic(t, "FoldCollision on a hand-made Request", func() {
		a, b, ok, err := (&Request{Commands: []Command{{Ref: "refs/heads/a"}, {Ref: "refs/heads/A"}}}).FoldCollision()
		var pe *ProtocolError
		if ok || a != "" || b != "" || !errors.As(err, &pe) {
			t.Errorf("got %q %q %v %v", a, b, ok, err)
		}
	})
}
