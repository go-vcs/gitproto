package repo

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// under reports the part of p below root, both absolute and cleaned. The match
// is on whole components: "/a/b2" is not under "/a/b", a root that ends with a
// separator (or is "/") matches like any other.
func under(root, p string) (string, bool) {
	if root == p {
		return "", true
	}
	pre := root
	if !strings.HasSuffix(pre, string(filepath.Separator)) {
		pre += string(filepath.Separator)
	}
	return strings.CutPrefix(p, pre)
}

// walkNoHops opens the caller's path under NoHops one component at a time, on
// handles, refusing a symlink at the moment it is opened: a check made on the
// path text before an open does not count, a component swapped for a symlink in
// between would be followed by os.Root as long as it stays inside a shared
// Confine. The result maps every directory of the path (root included), by its
// physical name, to the FileInfo of the handle that was opened for it; dir
// later compares what it opens by name against it.
func (c *opener) walkNoHops(callerAbs string) error {
	startPath, rest := "", ""
	var start *os.Root
	if c.base != nil {
		roots := []string{c.baseDir}
		if conf, err := sys.abs(c.o.Confine); err == nil {
			roots = append(roots, conf)
		}
		for _, r := range roots {
			if s, ok := under(r, callerAbs); ok {
				start, startPath, rest = c.base, c.baseDir, s
				break
			}
		}
		if start == nil {
			return fail(ErrConfined, callerAbs, "outside %s", c.baseDir)
		}
	} else {
		startPath = filepath.VolumeName(callerAbs) + string(filepath.Separator)
		rest, _ = under(startPath, callerAbs)
	}
	var comps []string
	for _, s := range strings.Split(rest, string(filepath.Separator)) {
		if s != "" {
			comps = append(comps, s)
		}
	}
	infos, pin, err := walkDirs(start, startPath, comps, sys.hop)
	if pin != nil {
		c.pins = append(c.pins, pin)
	}
	if err != nil {
		return err
	}
	c.walked = make(map[string]fs.FileInfo, len(infos))
	p := startPath
	c.walked[p] = infos[0]
	for i, name := range comps {
		p = filepath.Join(p, name)
		c.walked[p] = infos[i+1]
	}
	return nil
}

// callerDir opens a directory of the caller's own path (the git dir and the
// directory holding it) and, under NoHops, fails closed unless it is the very
// directory the symlink-refusing walk reached.
func (c *opener) callerDir(abs string) (*os.Root, error) {
	r, err := c.dir(abs)
	if err != nil || !c.o.NoHops {
		return r, err
	}
	if err = c.sameWalked(r, abs); err != nil {
		return nil, err // r is tracked in c.roots and closed with the rest
	}
	return r, nil
}

// sameWalked verifies that the directory opened by name is the one the walk
// reached for abs; a path the walk did not record is refused, never trusted.
func (c *opener) sameWalked(r *os.Root, abs string) error {
	w, ok := c.walked[abs]
	if !ok {
		return fail(ErrUnsupported, abs, "NoHops: the directory was not reached by the walk")
	}
	fi, err := r.Stat(".")
	if err != nil {
		return classify(err, abs)
	}
	if !os.SameFile(fi, w) {
		return fail(ErrUnsupported, abs, "NoHops: the directory is not the one reached without a symlink")
	}
	return nil
}

func closeAllPins(pins []io.Closer) {
	for _, p := range pins {
		p.Close()
	}
}
