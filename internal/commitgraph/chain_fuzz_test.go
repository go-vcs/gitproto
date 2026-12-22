package commitgraph

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-vcs/gitproto/packfile"
)

// chainDir lays out an objects directory holding two layers and a chain file
// built from mode: 0 the two in order, 1 reversed, 2 the first alone, 3 the
// second alone; extra is appended to the chain file as it is.
func chainDir(t testing.TB, low, high []byte, mode byte, extra []byte) string {
	t.Helper()
	obj := t.TempDir()
	dir := filepath.Join(obj, "info", "commit-graphs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var names [2]string
	for i, b := range [][]byte{sealed(low), sealed(high)} {
		if len(b) >= hashLen {
			names[i] = hex.EncodeToString(b[len(b)-hashLen:])
		} else {
			names[i] = hex.EncodeToString(make([]byte, hashLen))
		}
		if err := os.WriteFile(filepath.Join(dir, "graph-"+names[i]+".graph"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var chain string
	switch mode % 4 {
	case 0:
		chain = names[0] + "\n" + names[1] + "\n"
	case 1:
		chain = names[1] + "\n" + names[0] + "\n"
	case 2:
		chain = names[0] + "\n"
	default:
		chain = names[1] + "\n"
	}
	chain += string(extra)
	if err := os.WriteFile(filepath.Join(dir, "commit-graph-chain"), []byte(chain), 0o644); err != nil {
		t.Fatal(err)
	}
	return obj
}

// readLayers returns the layer files of a split graph git wrote, lowest first.
func readLayers(t testing.TB) (low, high []byte) {
	t.Helper()
	dir := repoWithGraph(t, true)
	info := filepath.Join(dir, ".git", "objects", "info", "commit-graphs")
	chain, err := os.ReadFile(filepath.Join(info, "commit-graph-chain"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i+hashLen*2 <= len(chain); i += hashLen*2 + 1 {
		ids = append(ids, string(chain[i:i+hashLen*2]))
	}
	if len(ids) < 2 {
		t.Fatalf("the chain holds %d layers", len(ids))
	}
	read := func(id string) []byte {
		b, err := os.ReadFile(filepath.Join(info, "graph-"+id+".graph"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return read(ids[0]), read(ids[1])
}

// FuzzOpenChain drives Open over two layers, with their BASE chunk, parent
// positions that cross layers, and a chain file that may list them in the
// wrong order, alone, or with trailing text. Whatever Open accepts must be safe
// to look up and obey the same bounds as one layer.
func FuzzOpenChain(f *testing.F) {
	low, high := readLayers(f)
	f.Add(low, high, byte(0), []byte{})
	f.Add(low, high, byte(1), []byte{})
	f.Add(low, high, byte(2), []byte("\n"))
	f.Add(high, low, byte(0), []byte("zz\n"))
	f.Fuzz(func(t *testing.T, low, high []byte, mode byte, extra []byte) {
		obj := chainDir(t, low, high, mode, extra)
		g, err := Open(obj, 1<<24)
		if err != nil {
			return // refused: the caller drops the graph
		}
		if g == nil {
			return
		}
		for _, l := range g.layers {
			for i := uint32(0); i < l.n; i++ {
				var id packfile.ID
				copy(id[:], l.oidl[int(i)*hashLen:])
				c, ok := g.Lookup(id)
				if !ok {
					t.Fatalf("id %d of a layer is not found", i)
				}
				if len(c.Parents) > MaxParents {
					t.Fatalf("%d parents, more than MaxParents", len(c.Parents))
				}
				for _, p := range c.Parents {
					if p == id {
						t.Fatalf("commit %d is its own parent", i)
					}
					if _, ok := g.Lookup(p); !ok {
						t.Fatalf("a parent of commit %d is outside the chain", i)
					}
				}
			}
		}
	})
}

// TestWriteChainSeedCorpus regenerates testdata/fuzz/FuzzOpenChain from the
// layers git writes: GITPROTO_WRITE_CORPUS=1.
func TestWriteChainSeedCorpus(t *testing.T) {
	if os.Getenv("GITPROTO_WRITE_CORPUS") == "" {
		t.Skip("GITPROTO_WRITE_CORPUS is not set")
	}
	low, high := readLayers(t)
	out := filepath.Join("testdata", "fuzz", "FuzzOpenChain")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, s := range []struct {
		low, high []byte
		mode      byte
		extra     string
	}{
		{low, high, 0, ""}, {low, high, 1, ""}, {low, high, 2, "\n"}, {high, low, 0, "zz\n"},
	} {
		body := "go test fuzz v1\n[]byte(" + strconv.Quote(string(s.low)) + ")\n[]byte(" + strconv.Quote(string(s.high)) +
			")\nbyte(" + strconv.Itoa(int(s.mode)) + ")\n[]byte(" + strconv.Quote(s.extra) + ")\n"
		if err := os.WriteFile(filepath.Join(out, "seed-"+strconv.Itoa(i+1)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
