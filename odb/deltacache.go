package odb

import (
	"container/list"
	"sync"

	"github.com/go-vcs/gitproto/packfile"
)

// deltaCacheBytes bounds what a store keeps of resolved delta chains (git's
// core.deltaBaseCacheLimit is 96 MiB; this store is shared by the calls of a
// server, so it keeps less).
const deltaCacheBytes = 32 << 20

// A delta chain is resolved from its base up, and the objects of one walk (the
// trees of consecutive commits) sit on the same chains: without a cache every
// read inflates the whole chain again. The cache keeps the resolved content of
// a pack entry, the base or any link, so a read starts from the nearest one.
// What it holds is never handed out: a caller gets a copy.
type deltaKey struct {
	p   *pack
	off int64
}

type deltaCache struct {
	mu    sync.Mutex
	bytes int64
	ll    *list.List // front = most recently used
	m     map[deltaKey]*list.Element
}

type deltaItem struct {
	k    deltaKey
	t    packfile.Type
	data []byte
}

func newDeltaCache() *deltaCache {
	return &deltaCache{ll: list.New(), m: make(map[deltaKey]*list.Element)}
}

// get returns the cached content, which the caller must not modify.
func (c *deltaCache) get(p *pack, off int64) (packfile.Type, []byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[deltaKey{p, off}]
	if !ok {
		return 0, nil, false
	}
	c.ll.MoveToFront(e)
	it := e.Value.(*deltaItem)
	return it.t, it.data, true
}

// put keeps data, which the caller must not modify afterwards. An entry that
// would take a fourth of the cache is not kept.
func (c *deltaCache) put(p *pack, off int64, t packfile.Type, data []byte) {
	n := int64(len(data))
	if n > deltaCacheBytes/4 {
		return
	}
	k := deltaKey{p, off}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		c.ll.MoveToFront(e)
		return
	}
	c.m[k] = c.ll.PushFront(&deltaItem{k, t, data})
	c.bytes += n
	for c.bytes > deltaCacheBytes {
		last := c.ll.Back()
		it := last.Value.(*deltaItem)
		c.ll.Remove(last)
		delete(c.m, it.k)
		c.bytes -= int64(len(it.data))
	}
}
