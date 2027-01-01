package odb

import (
	"bytes"
	"container/list"
	"sync"

	"github.com/go-vcs/gitproto/packfile"
)

// baseOverhead is what an entry of the delta base cache counts for on top of
// its bytes, so that a pack of tiny objects cannot fill the map for free.
const baseOverhead = 256

// base is a reconstructed object other deltas of its pack were applied to. It
// never changes once it is in the cache: a call reads data, and copies it before
// it gives it to a caller.
type base struct {
	key  visitKey
	t    packfile.Type
	data []byte
	made
}

// made is what an object cost to make from the base of its chain, its own entry
// included: what a call that finds it in the cache is charged, as if it had made
// it.
type made struct {
	depth  int    // the entries on the chain, 1 for one stored whole
	stored uint64 // the size they declare
	work   int64  // the size of the delta results
}

func (e *base) cost() int64 { return int64(cap(e.data)) + baseOverhead }

// baseCache keeps the bases of delta chains, the least recently used dropped
// first, as git's delta base cache does (packfile.c). It is bounded in bytes. A
// key holds the pack itself, not its name, so a pack installed under the name of
// a deleted one never answers for it. A nil baseCache keeps nothing.
type baseCache struct {
	mu     sync.Mutex
	max    int64
	held   int64
	closed bool
	lru    list.List // of *base, the most recently used in front
	at     map[visitKey]*list.Element
}

func newBaseCache(max int64) *baseCache {
	return &baseCache{max: max, at: map[visitKey]*list.Element{}}
}

// find returns the cached entry nearest to the object steps starts at, and its
// place in steps; nil when there is none.
func (c *baseCache) find(steps []step) (*base, int) {
	if c == nil {
		return nil, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, st := range steps {
		if el, ok := c.at[visitKey{st.p, st.off}]; ok {
			c.lru.MoveToFront(el)
			return el.Value.(*base), i
		}
	}
	return nil, 0
}

// keep adds data, the object at st, which nobody may write to any more. It keeps
// nothing for a pack the store let go of, or once the store is closed: a call
// that still reads such a pack would otherwise hold its index in memory for
// good.
func (c *baseCache) keep(st step, t packfile.Type, data []byte, m made) {
	if c == nil {
		return
	}
	e := &base{visitKey{st.p, st.off}, t, data, m}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || e.key.p.retired || e.cost() > c.max {
		return
	}
	if _, ok := c.at[e.key]; ok { // another call made it meanwhile
		return
	}
	c.at[e.key] = c.lru.PushFront(e)
	c.held += e.cost()
	for c.held > c.max {
		c.remove(c.lru.Back())
	}
}

// remove is called with mu held.
func (c *baseCache) remove(el *list.Element) {
	e := c.lru.Remove(el).(*base)
	delete(c.at, e.key)
	c.held -= e.cost()
}

// retire drops what came from the packs gone, and keeps nothing from them later.
// It goes over the cache once, however many they are: a repack can delete them by
// the hundred, and every read waits for the scan that calls this.
func (c *baseCache) retire(gone []*pack) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range gone {
		p.retired = true
	}
	for k, el := range c.at {
		if k.p.retired {
			c.remove(el)
		}
	}
}

// close drops everything, and keeps nothing later.
func (c *baseCache) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.held = 0
	c.lru.Init()
	clear(c.at)
}

// onePack says that the whole chain is in one pack. Only such a chain is
// cached, as in git: what an entry was made from then goes away with its pack.
func (c chain) onePack() bool {
	if c.baseLoose {
		return false
	}
	for _, st := range c.steps {
		if st.p != c.steps[0].p {
			return false
		}
	}
	return true
}

// charge charges b what making e costs a call that does not find it. The caller
// has charged the chain (takeChain) already. So a hit saves time, and passes no
// bound a miss is refused by.
func (e *base) charge(b *budget) error {
	if err := b.take(e.stored); err != nil {
		return err
	}
	if err := b.takeWork(uint64(e.work)); err != nil {
		return err
	}
	return b.takeShared(uint64(e.work))
}

// object is e as the object a caller asked for, in memory of its own.
func (e *base) object(max int) ([]byte, error) {
	if len(e.data) > max {
		return nil, limitf("object of %d bytes, bound is %d", len(e.data), max)
	}
	return bytes.Clone(e.data), nil
}
