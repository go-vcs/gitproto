package repo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// underRoot reports whether p is root or lies beneath it.
func underRoot(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// FuzzDiscoverTree builds a small tree from the input and discovers from its
// deepest directory. The first byte picks the options (bit 0 BareAll, bit 1
// Confine on the tree's root, bit 2 NoHops); each following byte picks what to
// create at one level: the low nibble the shape, bit 4 a core.bare=false
// config, bit 5 a commondir file, bit 6 core.worktree=../.. in the config.
//
// Invariants: no panic, no hang; a returned repository exists; under the
// default policy a repository the walk found is named `.git` (whatever its
// own config says); under Confine nothing returned lies outside it.
func FuzzDiscoverTree(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 1, 0, 0})
	f.Add([]byte{1, 2, 3, 4, 5})
	f.Add([]byte{1, 6, 7, 1, 8})
	f.Add([]byte{0, 9, 9, 9})
	f.Add([]byte{0, 0x13})                // bare-shaped, core.bare=false
	f.Add([]byte{0, 0x23, 2})             // bare-shaped with a commondir
	f.Add([]byte{0, 0x53})                // bare-shaped, core.worktree=../..
	f.Add([]byte{2, 0x72, 0x13, 0x22, 3}) // confined, mixed extras
	f.Add([]byte{4, 0x62, 0x62, 9})       // NoHops
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) == 0 {
			in = []byte{0}
		}
		if len(in) > 13 {
			in = in[:13]
		}
		mode, levels := in[0], in[1:]
		root := real(t, t.TempDir())
		d := root
		for i, b := range levels {
			d = filepath.Join(d, "d"+string(rune('a'+i)))
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Skip()
			}
			target := "" // the directory that is a git directory, if any
			switch b % 10 {
			case 1: // empty .git directory
				_ = os.Mkdir(filepath.Join(d, ".git"), 0o755)
			case 2: // minimal git dir named .git
				mini(d, ".git")
				target = filepath.Join(d, ".git")
			case 3: // bare-shaped directory
				mini(d, "")
				target = d
			case 4: // gitfile to nowhere
				_ = os.WriteFile(filepath.Join(d, ".git"), []byte("gitdir: ../nowhere\n"), 0o644)
			case 5: // garbage gitfile
				_ = os.WriteFile(filepath.Join(d, ".git"), []byte("\x00garbage"), 0o644)
			case 6: // dangling .git symlink
				_ = os.Symlink("missing", filepath.Join(d, ".git"))
			case 7: // FIFO .git
				_ = mkfifo(filepath.Join(d, ".git"))
			case 8: // HEAD only
				_ = os.WriteFile(filepath.Join(d, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
			case 9: // gitfile to the parent's .git
				_ = os.WriteFile(filepath.Join(d, ".git"), []byte("gitdir: ../.git\n"), 0o644)
			}
			if target == "" {
				continue
			}
			var cfg string
			if b&0x10 != 0 {
				cfg += "[core]\n\tbare = false\n"
			}
			if b&0x40 != 0 {
				cfg += "[core]\n\tworktree = ../..\n"
			}
			if cfg != "" {
				_ = os.WriteFile(filepath.Join(target, "config"), []byte(cfg), 0o644)
			}
			if b&0x20 != 0 {
				_ = os.WriteFile(filepath.Join(target, "commondir"), []byte("..\n"), 0o644)
			}
		}
		o := Options{Ceilings: []string{filepath.Dir(root)}, NoHops: mode&4 != 0}
		if mode&1 != 0 {
			o.Bare = BareAll
		}
		if mode&2 != 0 {
			o.Confine = root
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			r, err := Discover(d, o)
			if err != nil {
				return
			}
			defer r.Close()
			if _, serr := os.Stat(r.GitDir); serr != nil {
				t.Errorf("GitDir %s: %v", r.GitDir, serr)
			}
			// git's rule (setup.c is_implicit_bare_repo), restated here
			// from the C source on slash-normalised paths.
			gd := filepath.ToSlash(r.GitDir)
			if o.Bare != BareAll && !strings.HasSuffix(gd, "/.git") &&
				!strings.Contains(gd, "/.git/worktrees/") && !strings.Contains(gd, "/.git/modules/") {
				t.Errorf("default policy returned %s, not an implicit bare repo by git's rule", r.GitDir)
			}
			if o.Confine != "" {
				for _, p := range []string{r.GitDir, r.CommonDir, r.WorkTree, r.ObjectsDir} {
					if p != "" && !underRoot(root, p) {
						t.Errorf("Confine %s returned %s", root, p)
					}
				}
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Discover hung")
		}
	})
}

// FuzzParseCeilings: never panics; every entry is absolute and clean; an empty
// entry anywhere is exactly what sets resolved.
func FuzzParseCeilings(f *testing.F) {
	f.Add("")
	f.Add("/a:/b")
	f.Add("/a::/b")
	f.Add("rel:/a:")
	f.Add(":")
	f.Add("/a/../b//c/:/d/.")
	f.Fuzz(func(t *testing.T, s string) {
		dirs, resolved := ParseCeilings(s)
		want := s != "" && func() bool {
			for _, e := range strings.Split(s, string(os.PathListSeparator)) {
				if e == "" {
					return true
				}
			}
			return false
		}()
		if resolved != want {
			t.Fatalf("ParseCeilings(%q) resolved=%v", s, resolved)
		}
		for _, d := range dirs {
			if !filepath.IsAbs(d) || filepath.Clean(d) != d {
				t.Fatalf("ParseCeilings(%q) kept %q", s, d)
			}
		}
	})
}

// FuzzOptionsFromEnv: never panics; alternates are always refused; a refusal
// carries zero Options; an empty variable is unset.
func FuzzOptionsFromEnv(f *testing.F) {
	f.Add("", "", "", "", "", "", "")
	f.Add("/g", "/w", "/c", "/o", "/a:/b", "true", "")
	f.Add("", "", "", "", "", "maybe", "")
	f.Add("", "", "", "", "", "", "/alt")
	f.Add("g", "w", "c", "o", "::", "2", "")
	f.Fuzz(func(t *testing.T, gd, wt, cd, od, ceil, across, alt string) {
		env := map[string]string{
			"GIT_DIR": gd, "GIT_WORK_TREE": wt, "GIT_COMMON_DIR": cd,
			"GIT_OBJECT_DIRECTORY": od, "GIT_CEILING_DIRECTORIES": ceil,
			"GIT_DISCOVERY_ACROSS_FILESYSTEM": across, "GIT_ALTERNATE_OBJECT_DIRECTORIES": alt,
		}
		o, err := OptionsFromEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
		if alt != "" {
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("alternates %q: %v", alt, err)
			}
		}
		if err != nil {
			if o.GitDir != "" || o.WorkTree != "" || len(o.Ceilings) != 0 || o.AcrossFilesystems {
				t.Fatalf("refused but %+v", o)
			}
			return
		}
		if o.GitDir != gd || o.WorkTree != wt || o.CommonDir != cd || o.ObjectsDir != od {
			t.Fatalf("paths not carried: %+v", o)
		}
		for _, c := range o.Ceilings {
			if !filepath.IsAbs(c) {
				t.Fatalf("relative ceiling %q", c)
			}
		}
	})
}

func mini(d, name string) {
	g := filepath.Join(d, name)
	_ = os.MkdirAll(filepath.Join(g, "objects"), 0o755)
	_ = os.MkdirAll(filepath.Join(g, "refs"), 0o755)
	_ = os.WriteFile(filepath.Join(g, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
}
