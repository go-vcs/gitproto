package repo

import (
	"path/filepath"
	"testing"
)

// Containment is judged on whole path components.
func TestUnder(t *testing.T) {
	for _, c := range []struct {
		root, p, rest string
		ok            bool
	}{
		{"/srv/Babs", "/srv/Babs/x/y", "x/y", true},
		{"/srv/Babs", "/srv/Babs", "", true},
		{"/srv/Babs", "/srv/Babs2/x", "", false},
		{"/srv/Babs", "/srv/Bab", "", false},
		{"/srv/Babs/", "/srv/Babs/x", "x", true},
		{"/srv/Babs/", "/srv/Babs2/x", "", false},
		{"/", "/x/y", "x/y", true},
		{"/", "/", "", true},
		{"/srv", "/other", "", false},
	} {
		c.root, c.p, c.rest = filepath.FromSlash(c.root), filepath.FromSlash(c.p), filepath.FromSlash(c.rest)
		rest, ok := under(c.root, c.p)
		if ok != c.ok || (ok && rest != c.rest) {
			t.Errorf("under(%q, %q) = %q, %v; want %q, %v", c.root, c.p, rest, ok, c.rest, c.ok)
		}
	}
}
