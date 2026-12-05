package repo

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// FuzzDiscoverTree builds a small tree from the input (each byte picks what to
// create at one level) and discovers from its deepest directory: no panic, no
// hang, and a returned repository has a GitDir that exists.
func FuzzDiscoverTree(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 0})
	f.Add([]byte{2, 3, 4, 5})
	f.Add([]byte{6, 7, 1, 8})
	f.Add([]byte{9, 9, 9})
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 12 {
			in = in[:12]
		}
		root := real(t, t.TempDir())
		d := root
		for i, b := range in {
			d = filepath.Join(d, "d"+string(rune('a'+i)))
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Skip()
			}
			switch b % 10 {
			case 1: // empty .git directory
				_ = os.Mkdir(filepath.Join(d, ".git"), 0o755)
			case 2: // minimal git dir named .git
				mini(d, ".git")
			case 3: // bare-shaped directory
				mini(d, "")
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
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			r, err := Discover(d, Options{Bare: BareAll, Ceilings: []string{filepath.Dir(root)}})
			if err == nil {
				if _, serr := os.Stat(r.GitDir); serr != nil {
					t.Errorf("GitDir %s: %v", r.GitDir, serr)
				}
				r.Close()
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Discover hung")
		}
	})
}

func mini(d, name string) {
	g := filepath.Join(d, name)
	_ = os.MkdirAll(filepath.Join(g, "objects"), 0o755)
	_ = os.MkdirAll(filepath.Join(g, "refs"), 0o755)
	_ = os.WriteFile(filepath.Join(g, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
}
