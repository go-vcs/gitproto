package receivepack

import (
	"strings"

	"golang.org/x/text/unicode/norm"
)

// FoldKey is the name a case-insensitive or normalising file system (macOS
// HFS+/APFS, Windows NTFS) would give to ref: Unicode normalisation form C,
// then lower case. Two refs with the same FoldKey are one file there.
func FoldKey(ref string) string {
	return strings.ToLower(norm.NFC.String(ref))
}

// FoldCollision reports the first two commands whose refs differ but have the
// same FoldKey ("refs/heads/Main" and "refs/heads/main", or the NFC and NFD
// spellings of an accented name). Parse accepts such commands, as git on a
// case-sensitive file system does; a forge whose ref storage folds names
// refuses the request when this returns ok.
func (r *Request) FoldCollision() (a, b string, ok bool) {
	seen := make(map[string]string, len(r.Commands))
	for _, c := range r.Commands {
		k := FoldKey(c.Ref)
		if prev, dup := seen[k]; dup && prev != c.Ref {
			return prev, c.Ref, true
		}
		seen[k] = c.Ref
	}
	return "", "", false
}
