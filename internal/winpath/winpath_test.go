package winpath

import "testing"

func TestRooted(t *testing.T) {
	for _, c := range []struct {
		p    string
		want bool
	}{
		// Not rooted, though long enough to reach every part of the rule: they
		// come first, so the value is asserted before "" is indexed.
		{"g/x", false}, {"C:/g", false}, {`C:\g`, false}, {"C:g", false},
		{"//h/s", false}, {`\\h\s`, false}, {`/\h\s`, false}, {`\/h\s`, false},
		{`\??\C:\x`, false}, {"/?", false}, {"", false},
		{"/", true}, {`\`, true}, {"/g/x", true}, {`\g\x`, true}, {`/g\x`, true},
	} {
		if got := Rooted(c.p); got != c.want {
			t.Fatalf("Rooted(%q) = %v, want %v", c.p, got, c.want)
		}
	}
}
