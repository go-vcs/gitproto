package odb

import (
	"os"
	"path/filepath"
	"testing"
)

// probeDir returns a probe on a directory that holds pack/a.pack, and that
// file's open handle and stat.
func probeDir(t testing.TB) (dir string, d *dirProbe, f *os.File, fi os.FileInfo) {
	t.Helper()
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack", "a.pack"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	if d, err = newDirProbe(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.close() })
	if f, err = root.Open("pack/a.pack"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if fi, err = f.Stat(); err != nil {
		t.Fatal(err)
	}
	return dir, d, f, fi
}

// The probe says yes for the file that was opened and no for everything a gc or
// a repack can leave under its name.
func TestDirProbeSame(t *testing.T) {
	const name = "pack/a.pack"
	for _, tc := range []struct {
		what   string
		change func(t *testing.T, dir, path string)
		want   bool
	}{
		{"untouched", func(*testing.T, string, string) {}, true},
		{"removed", func(t *testing.T, _, path string) { must(t, os.Remove(path)) }, false},
		{"replaced by a copy", func(t *testing.T, _, path string) {
			must(t, os.WriteFile(path+".new", []byte("a"), 0o644))
			must(t, os.Rename(path+".new", path))
		}, false},
		{"renamed away", func(t *testing.T, _, path string) { must(t, os.Rename(path, path+".old")) }, false},
		{"a symlink to the same file", func(t *testing.T, _, path string) {
			must(t, os.Rename(path, path+".old"))
			must(t, os.Symlink("a.pack.old", path))
		}, false},
		{"directory renamed away", func(t *testing.T, dir, _ string) {
			must(t, os.Rename(filepath.Join(dir, "pack"), filepath.Join(dir, "old")))
		}, false},
		{"directory replaced", func(t *testing.T, dir, path string) {
			must(t, os.Rename(filepath.Join(dir, "pack"), filepath.Join(dir, "old")))
			must(t, os.Mkdir(filepath.Join(dir, "pack"), 0o755))
			must(t, os.WriteFile(path, []byte("a"), 0o644))
		}, false},
	} {
		t.Run(tc.what, func(t *testing.T) {
			if tc.what != "untouched" {
				pruneSkip(t)
			}
			dir, d, _, fi := probeDir(t)
			tc.change(t, dir, filepath.Join(dir, "pack", "a.pack"))
			if got := d.same(name, fi); got != tc.want {
				t.Fatalf("same = %v, want %v", got, tc.want)
			}
		})
	}
}

// BenchmarkPackCurrent compares the probe with the os.Root.Lstat it replaces.
func BenchmarkPackCurrent(b *testing.B) {
	dir, d, _, fi := probeDir(b)
	root, err := os.OpenRoot(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer root.Close()
	b.Run("probe", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !d.same("pack/a.pack", fi) {
				b.Fatal("not the same file")
			}
		}
	})
	b.Run("root.Lstat", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			now, err := root.Lstat("pack/a.pack")
			if err != nil || !os.SameFile(now, fi) {
				b.Fatal("not the same file")
			}
		}
	})
}
