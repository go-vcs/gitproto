package winpath

import "testing"

func TestRooted(t *testing.T) {
	for p, want := range map[string]bool{
		"/": true, `\`: true, "/g/x": true, `\g\x`: true, `/g\x`: true,
		"": false, "g/x": false, "C:/g": false, `C:\g`: false, "C:g": false,
		"//h/s": false, `\\h\s`: false, `/\h\s`: false, `\/h\s`: false,
		`\??\C:\x`: false, "/?": false,
	} {
		if got := Rooted(p); got != want {
			t.Errorf("Rooted(%q) = %v, want %v", p, got, want)
		}
	}
}
