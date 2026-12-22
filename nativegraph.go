package gitproto

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-vcs/gitproto/internal/commitgraph"
	"github.com/go-vcs/gitproto/internal/nonblock"
	"github.com/go-vcs/gitproto/packfile"
)

const (
	// graphMaxBytes bounds what the layers of a commit-graph may add up to.
	graphMaxBytes = 256 << 20
	// graphTTL bounds how long a loaded graph (or its absence) is believed when
	// the files that name it show no change.
	graphTTL = time.Minute
)

// packedRefsMax bounds the packed-refs read to look for replace refs; a larger
// file is not scanned and the graph is not used. A variable only so a test can
// lower it.
var packedRefsMax = 64 << 20

// graphCache is the commit-graph of a GitRepo, loaded when the native pack
// writer first needs it and again when objects/info/commit-graph-chain or
// objects/info/commit-graph changes (size or mtime) or graphTTL has passed.
// The graph is trusted as git trusts its own: whoever can write it can write
// the repository, and commitgraph.Open checks that a file is consistent, not
// that it is true. A file that is not consistent is dropped and counted, a
// commit the graph lacks is read from the object store, and the planner reads
// the commits it starts from and the ones that bound what the client has, so a
// forged answer about those costs the graph, not the pack (a forged ancestry
// further back is not checked, as in git).
type graphCache struct {
	mu      sync.Mutex
	loaded  bool
	at      time.Time
	key     [2]fileKey
	g       *commitgraph.Graph
	refused int64 // graphs Open refused
	last    error // the last of those refusals
}

// CommitGraphRefusals reports how many times the commit-graph of the
// repository was refused as inconsistent (or unreadable) and the last reason;
// the pack was then written without it.
func (g *GitRepo) CommitGraphRefusals() (int64, error) {
	c := &g.nativeStore().graph
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refused, c.last
}

type fileKey struct {
	size int64
	mod  time.Time
	ok   bool
}

func keyOf(path string) fileKey {
	fi, err := os.Stat(path)
	if err != nil {
		return fileKey{}
	}
	return fileKey{fi.Size(), fi.ModTime(), true}
}

// get returns the graph of the repository whose objects directory is od, or nil
// when there is none, it is not consistent, or something makes git ignore it.
func (c *graphCache) get(od string) *commitgraph.Graph {
	info := filepath.Join(od, "info")
	key := [2]fileKey{keyOf(filepath.Join(info, "commit-graphs", "commit-graph-chain")), keyOf(filepath.Join(info, "commit-graph"))}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := now()
	if c.loaded && c.key == key && t.Sub(c.at) < graphTTL && t.Sub(c.at) >= 0 {
		return c.g
	}
	c.loaded, c.at, c.key, c.g = true, t, key, nil
	if !key[0].ok && !key[1].ok {
		return nil // no graph: nothing to protect from a replace ref
	}
	if replaceRefs(filepath.Dir(od)) {
		return nil // git ignores the graph when a replace ref can change a commit
	}
	g, err := commitgraph.Open(od, graphMaxBytes)
	if err != nil {
		c.refused++
		c.last = err
		return nil
	}
	c.g = g
	return c.g
}

// replaceRefs reports whether refs/replace/ may hold a ref in the common
// directory common (a loose one, or a line of packed-refs): true also when that
// cannot be told.
func replaceRefs(common string) bool {
	// A directory left empty by a deleted ref holds none.
	found := false
	err := filepath.WalkDir(filepath.Join(common, "refs", "replace"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	if found || (err != nil && !os.IsNotExist(err)) {
		return true
	}
	pr := filepath.Join(common, "packed-refs")
	if _, bad, err := nonblock.NotRegular(pr); bad {
		return true // a FIFO or a device: not read, cannot tell
	} else if err != nil {
		return !os.IsNotExist(err)
	}
	f, err := os.OpenFile(pr, os.O_RDONLY|nonblock.Flag, 0)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !nonblock.IsRegular(st) {
		return true
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(packedRefsMax)+1))
	if err != nil || len(data) > packedRefsMax {
		return true
	}
	return bytes.Contains(data, []byte(" refs/replace/"))
}

// commitInfo is packwrite.Request.CommitInfo over the graph g.
func commitInfo(g *commitgraph.Graph) func(packfile.ID) (packfile.ID, []packfile.ID, int64, bool) {
	return func(id packfile.ID) (packfile.ID, []packfile.ID, int64, bool) {
		c, ok := g.Lookup(id)
		if !ok {
			return packfile.ID{}, nil, 0, false
		}
		return c.Tree, c.Parents, c.When, true
	}
}
