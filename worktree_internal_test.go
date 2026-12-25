package gitproto

import (
	"strings"
	"testing"
)

func TestLookupPacked(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	file := "# pack-refs with: peeled fully-peeled sorted \n" +
		a + " refs/heads/main\n" +
		"^" + b + "\n" +
		b + " refs/heads/other\n"
	for _, c := range []struct {
		name, id string
		ok       bool
	}{
		{"refs/heads/main", a, true},
		{"refs/heads/other", b, true},
		{"refs/heads/mai", "", false},
		{"refs/heads/main2", "", false},
		{"", "", false},
	} {
		id, ok := lookupPacked([]byte(file), c.name)
		if id != c.id || ok != c.ok {
			t.Errorf("%q = %q %v, want %q %v", c.name, id, ok, c.id, c.ok)
		}
	}
	if _, ok := lookupPacked([]byte(strings.Repeat("A", 40)+" refs/x\n"), "refs/x"); ok {
		t.Error("an upper-case id was accepted")
	}
	if _, ok := lookupPacked([]byte(a+" refs/x"), "refs/x"); !ok {
		t.Error("a last line without a newline was missed")
	}
	if _, ok := lookupPacked(nil, "refs/x"); ok {
		t.Error("an empty file answered")
	}
}

func FuzzLookupPacked(f *testing.F) {
	a := strings.Repeat("a", 40)
	f.Add([]byte(a+" refs/heads/main\n"), "refs/heads/main")
	f.Add([]byte("# c\n^"+a+"\n"), "")
	f.Add([]byte("\n\n\n"), "x")
	f.Fuzz(func(t *testing.T, b []byte, name string) {
		id, ok := lookupPacked(b, name)
		if ok && (len(id) != 40 || !ValidOID(id)) {
			t.Fatalf("bad id %q", id)
		}
		if !ok && id != "" {
			t.Fatalf("id %q without ok", id)
		}
	})
}
