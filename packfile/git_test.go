package packfile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeRepo builds a repository whose history deltifies well and returns its
// path.
func makeRepo(t *testing.T, commits int) string {
	t.Helper()
	needGit(t)
	dir := t.TempDir()
	gitCmd(t, dir, nil, "init", "-q", "-b", "main")
	body := strings.Repeat("the quick brown fox jumps over the lazy dog\n", 200)
	for i := 0; i < commits; i++ {
		writeFile(t, filepath.Join(dir, "a.txt"), []byte(body+fmt.Sprintf("revision %d\n", i)))
		writeFile(t, filepath.Join(dir, "sub", "b.txt"), []byte(fmt.Sprintf("%s%d\n", body[:3000], i*7)))
		writeFile(t, filepath.Join(dir, fmt.Sprintf("f%d", i)), []byte{byte(i)})
		gitCmd(t, dir, nil, "add", "-A")
		gitCmd(t, dir, nil, "commit", "-q", "-m", fmt.Sprintf("c%d", i))
	}
	gitCmd(t, dir, nil, "tag", "-a", "-m", "annotated", "v1")
	return dir
}

// TestIdenticalToGitIndexPack indexes what git pack-objects emits (deltas
// included) and compares the pack and the idx byte for byte with the files
// `git index-pack` writes for the same stream, then lets git verify ours.
func TestIdenticalToGitIndexPack(t *testing.T) {
	repo := makeRepo(t, 12)
	for name, args := range map[string][]string{
		"ofs-delta": {"pack-objects", "--stdout", "--revs", "--window=50", "--depth=50", "--delta-base-offset"},
		"ref-delta": {"pack-objects", "--stdout", "--revs", "--window=50", "--depth=50"},
	} {
		t.Run(name, func(t *testing.T) {
			pack := gitCmd(t, repo, []byte("HEAD\nv1\n"), args...)
			res := mustIndex(t, pack, nil, Limits{})
			got, err := os.ReadFile(res.PackPath)
			if err != nil || !bytes.Equal(got, pack) {
				t.Fatalf("pack differs from its input: %v", err)
			}
			ref := t.TempDir()
			writeFile(t, filepath.Join(ref, "x.pack"), pack)
			gitCmd(t, repo, nil, "index-pack", "--strict", "-o", filepath.Join(ref, "x.idx"), filepath.Join(ref, "x.pack"))
			want, _ := os.ReadFile(filepath.Join(ref, "x.idx"))
			have, _ := os.ReadFile(res.IdxPath)
			if !bytes.Equal(want, have) {
				t.Fatalf("idx differs from git index-pack (%d vs %d bytes)", len(have), len(want))
			}
			gitCmd(t, repo, nil, "verify-pack", res.IdxPath)
			if res.Appended != 0 || res.Objects != len(res.Types) {
				t.Fatalf("%+v", res)
			}
		})
	}
}

// TestThinPackAgainstStore completes a thin pack from the repository, and git
// accepts the completed pack as self-contained.
func TestThinPackAgainstStore(t *testing.T) {
	repo := makeRepo(t, 6)
	pack := gitCmd(t, repo, []byte("HEAD\n^HEAD~1\n"), "pack-objects", "--stdout", "--revs", "--thin", "--delta-base-offset")
	// Without the store the pack cannot be completed.
	refuses(t, "no store", pack, nil, Limits{}, ErrMissingBase, "")
	refuses(t, "empty store", pack, mapStore{}, Limits{}, ErrMissingBase, "")
	res := mustIndex(t, pack, gitStore{t, repo}, Limits{})
	if res.Appended == 0 {
		t.Skip("git produced no thin delta for this history")
	}
	gitCmd(t, repo, nil, "verify-pack", res.IdxPath)
	// The completed pack stands alone: git's own index-pack over a copy of it,
	// in an empty repository, finds every base.
	empty := t.TempDir()
	gitCmd(t, empty, nil, "init", "-q")
	data, _ := os.ReadFile(res.PackPath)
	gitCmd(t, empty, data, "index-pack", "--stdin")
	ref := filepath.Join(t.TempDir(), "x.idx")
	gitCmd(t, empty, nil, "index-pack", "-o", ref, res.PackPath)
	want, _ := os.ReadFile(ref)
	have, _ := os.ReadFile(res.IdxPath)
	if !bytes.Equal(want, have) {
		t.Fatal("idx of the completed pack differs from git index-pack")
	}
	head := strings.TrimSpace(string(gitCmd(t, repo, nil, "rev-parse", "HEAD")))
	id, _ := ParseID(head)
	if !res.Has(id) {
		t.Fatal("HEAD missing from the result")
	}
}

// TestObjects streams the verified objects of a delta-heavy pack, thin bases
// included, and checks each content against its id and against git.
func TestObjects(t *testing.T) {
	repo := makeRepo(t, 8)
	pack := gitCmd(t, repo, []byte("HEAD\nHEAD~3\n^HEAD~4\n"), "pack-objects", "--stdout", "--revs", "--thin", "--window=50", "--depth=50", "--delta-base-offset")
	res := mustIndex(t, pack, gitStore{t, repo}, Limits{})
	seen := map[ID]bool{}
	err := res.Walk(t.Context(), func(id ID, ty Type, data []byte) error {
		if hashObject(ty, data) != id || res.Types[id] != ty || seen[id] {
			t.Errorf("object %s: wrong content, type or repeated", id)
		}
		seen[id] = true
		if ty == Commit {
			if want := gitCmd(t, repo, nil, "cat-file", "commit", id.String()); !bytes.Equal(want, data) {
				t.Errorf("commit %s differs from git", id)
			}
		}
		return nil
	})
	if err != nil || len(seen) != res.Objects {
		t.Fatalf("%v: %d of %d objects", err, len(seen), res.Objects)
	}
	stop := errors.New("stop")
	if err := res.Walk(t.Context(), func(ID, Type, []byte) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("callback error not returned: %v", err)
	}
}

func TestEmptyPack(t *testing.T) {
	res := mustIndex(t, buildPack(), nil, Limits{})
	if res.Objects != 0 {
		t.Fatalf("%+v", res)
	}
	needGit(t)
	empty := t.TempDir()
	gitCmd(t, empty, nil, "init", "-q")
	gitCmd(t, empty, buildPack(), "index-pack", "--stdin", "--strict")
}
