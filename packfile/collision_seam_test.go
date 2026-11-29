package packfile

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"hash"
	"testing"
)

// markHash reports a collision for an input that carries the marker, as a
// collision-detecting SHA-1 does for an attack block: it stands in for a real
// attack, which is not committed here.
type markHash struct {
	hash.Hash
	hit bool
}

const collisionMarker = "COLLIDE"

func (m *markHash) Write(p []byte) (int, error) {
	m.hit = m.hit || bytes.Contains(p, []byte(collisionMarker))
	return m.Hash.Write(p)
}

func (m *markHash) CollisionResistantSum(b []byte) ([]byte, bool) {
	return m.Hash.Sum(b), m.hit
}

func withMarkHash(t *testing.T) {
	t.Helper()
	old := newObjectHash
	t.Cleanup(func() { newObjectHash = old })
	newObjectHash = func(typ Type, n int) hash.Hash {
		h := &markHash{Hash: sha1.New()}
		h.Write(objHeader(typ, n))
		return h
	}
}

// A collision seen while hashing is an ErrCollision wherever an object is
// hashed: a received object, a delta result, a base read from the store.
func TestCollisionIsReportedWhereverAnObjectIsHashed(t *testing.T) {
	withMarkHash(t)
	bad := []byte("a blob that carries " + collisionMarker + " and is long enough")

	var received packBuilder
	received.blob(bad)
	// A received commit is hashed and parsed whole: the collision wins over
	// a parse that would have passed.
	var commit packBuilder
	cm := append(commitOf(ID{1}), collisionMarker...)
	commit.add(pobj{typ: 1, data: cm}, cm, 1)
	var delta packBuilder
	b := delta.blob(pattern(500, 1))
	d, res := delta.grown(b, []byte(collisionMarker))
	_ = res
	delta.add(pobj{typ: typeOfsDelta, base: b, data: d}, res, 3)
	var thin packBuilder
	st := mapStore{}
	thin.thin(st, bad, []byte("x"))

	for _, c := range []struct {
		name string
		pack []byte
		st   Store
	}{
		{"a received object", fastPack(received.objs), nil},
		{"a received commit", fastPack(commit.objs), nil},
		{"a delta result", fastPack(delta.objs), nil},
		{"a base read from the store", fastPack(thin.objs), st},
	} {
		res, _, err := index(t, c.pack, c.st, Limits{})
		if !errors.Is(err, ErrCollision) || res != nil {
			t.Errorf("%s: err %v, result %v, want ErrCollision", c.name, err, res != nil)
		}
	}
}
