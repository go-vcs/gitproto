//go:build !unix

package repo

// hostDev: the documentation of git's discovery does not define a file-system
// boundary where there is no st_dev, so none is applied.
func hostDev(string) (uint64, bool, error) { return 0, false, nil }
